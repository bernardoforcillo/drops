package pgxdriver

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bernardoforcillo/drops/pg"
)

// Logical replication.
//
// The driver implements [pg.LogicalStreamer], so [pg.Stream] and
// drops/mirror's LogicalSource work over a pgx pool:
//
//	db := pg.New(pgxdriver.New(pool))
//	stream, err := pg.Stream(db, ctx, "mirror_orders", 0, map[string]string{
//	    "publication_names": "mirror_orders",
//	})
//
// Each stream opens its own replication connection, built from the
// pool's connection settings with replication=database. The pool's
// connections are not used for it: a replication connection speaks a
// different protocol and cannot run ordinary statements.
//
// The decoder is pgoutput, the plugin built into PostgreSQL since 10.
// The slot must have been created with it, and the publication the
// stream reads from goes in the "publication_names" argument.
// "proto_version" defaults to 1.
//
// Values arrive the way the sinks in drops/mirror take them: NULL as
// nil, booleans, integers and floats as Go numbers, bytea as []byte,
// timestamps and dates as time.Time, and every other type as its
// PostgreSQL text form (numeric, uuid, json and arrays included, so
// nothing is rounded or re-encoded). A large value that an UPDATE did
// not change is [pg.Unchanged], unless the table's REPLICA IDENTITY is
// FULL and the old row carries it.

var _ pg.LogicalStreamer = (*poolDriver)(nil)

// statusInterval is how often a stream reports its position to the
// server when nothing else makes it. It is well under the server's
// default wal_sender_timeout of 60s.
const statusInterval = 10 * time.Second

// replicationConn opens a connection in logical replication mode with
// the pool's settings.
func replicationConn(ctx context.Context, pool *pgxpool.Pool) (*pgconn.PgConn, error) {
	cfg := pool.Config().ConnConfig.Config.Copy()
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["replication"] = "database"
	// A cancel request to a walsender ends the stream. Waking a
	// blocked read must only move the socket deadline.
	cfg.BuildContextWatcherHandler = func(c *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.DeadlineContextWatcherHandler{Conn: c.Conn()}
	}
	return pgconn.ConnectConfig(ctx, cfg)
}

// CreateReplicationSlot implements [pg.LogicalStreamer].
//
// It does not export a snapshot: a snapshot lives only as long as the
// connection that created the slot, and this method has no way to hand
// that connection back. Use [CreateSlotWithSnapshot] for an initial
// copy that has to line up with the stream.
func (d *poolDriver) CreateReplicationSlot(ctx context.Context, name, plugin string, opts pg.SlotOptions) (pg.SlotHandle, error) {
	if opts.ExportSnapshot {
		return pg.SlotHandle{}, errors.New("drops/pgxdriver: CreateReplicationSlot cannot keep an exported snapshot alive; use pgxdriver.CreateSlotWithSnapshot")
	}
	conn, err := replicationConn(ctx, d.pool)
	if err != nil {
		return pg.SlotHandle{}, err
	}
	defer conn.Close(context.Background())
	h, err := createSlot(ctx, conn, name, plugin, opts.Temporary, false)
	return h, err
}

// CreateSlotWithSnapshot creates a slot and exports a snapshot at its
// consistent point, for [pg.WithSnapshot].
//
// The snapshot can be imported only while the connection that created
// it is open, so the connection stays open until release is called.
// Copy the data inside [pg.WithSnapshot], then call release, then
// start the stream. A temporary slot is dropped when release closes
// the connection, so it is only useful with a stream on the same
// connection, which this function does not offer.
func CreateSlotWithSnapshot(ctx context.Context, pool *pgxpool.Pool, name, plugin string) (h pg.SlotHandle, release func() error, err error) {
	conn, err := replicationConn(ctx, pool)
	if err != nil {
		return pg.SlotHandle{}, nil, err
	}
	h, err = createSlot(ctx, conn, name, plugin, false, true)
	if err != nil {
		conn.Close(context.Background())
		return pg.SlotHandle{}, nil, err
	}
	return h, func() error { return conn.Close(context.Background()) }, nil
}

func createSlot(ctx context.Context, conn *pgconn.PgConn, name, plugin string, temporary, export bool) (pg.SlotHandle, error) {
	action := "NOEXPORT_SNAPSHOT"
	if export {
		action = "EXPORT_SNAPSHOT"
	}
	res, err := pglogrepl.CreateReplicationSlot(ctx, conn, name, plugin, pglogrepl.CreateReplicationSlotOptions{
		Temporary:      temporary,
		SnapshotAction: action,
	})
	if err != nil {
		return pg.SlotHandle{}, err
	}
	lsn, err := pg.ParseLSN(res.ConsistentPoint)
	if err != nil {
		return pg.SlotHandle{}, err
	}
	return pg.SlotHandle{Name: res.SlotName, ConsistentPoint: lsn, SnapshotName: res.SnapshotName}, nil
}

// StartReplication implements [pg.LogicalStreamer].
func (d *poolDriver) StartReplication(ctx context.Context, slot string, start uint64, pluginArgs map[string]string) (pg.ReplicationStream, error) {
	var plugin string
	if err := d.pool.QueryRow(ctx,
		"SELECT coalesce(plugin, '') FROM pg_replication_slots WHERE slot_name = $1", slot).Scan(&plugin); err != nil {
		return nil, fmt.Errorf("drops/pgxdriver: slot %q: %w", slot, err)
	}
	if plugin != pg.PluginPgOutput {
		return nil, fmt.Errorf("drops/pgxdriver: slot %q uses the %q plugin; this driver decodes only %q", slot, plugin, pg.PluginPgOutput)
	}
	args, err := pgoutputArgs(pluginArgs)
	if err != nil {
		return nil, err
	}
	conn, err := replicationConn(ctx, d.pool)
	if err != nil {
		return nil, err
	}
	if err := pglogrepl.StartReplication(ctx, conn, slot, pglogrepl.LSN(start), pglogrepl.StartReplicationOptions{PluginArgs: args}); err != nil {
		conn.Close(context.Background())
		return nil, err
	}
	return &stream{
		conn:      conn,
		relations: map[uint32]*pglogrepl.RelationMessage{},
		types:     pgtype.NewMap(),
	}, nil
}

// pgoutputArgs renders the plugin options as START_REPLICATION wants
// them: name 'value', sorted so the command is stable.
func pgoutputArgs(in map[string]string) ([]string, error) {
	args := map[string]string{"proto_version": "1"}
	for k, v := range in {
		args[k] = v
	}
	if args["publication_names"] == "" {
		return nil, errors.New(`drops/pgxdriver: pgoutput needs the "publication_names" plugin argument`)
	}
	if args["proto_version"] != "1" {
		return nil, fmt.Errorf("drops/pgxdriver: proto_version %q is not supported; use 1", args["proto_version"])
	}
	names := make([]string, 0, len(args))
	for k := range args {
		for _, r := range k {
			if !(r >= 'a' && r <= 'z' || r == '_') {
				return nil, fmt.Errorf("drops/pgxdriver: invalid plugin argument name %q", k)
			}
		}
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]string, len(names))
	for i, k := range names {
		out[i] = k + " '" + strings.ReplaceAll(args[k], "'", "''") + "'"
	}
	return out, nil
}

// stream is a pgoutput replication stream.
//
// One goroutine calls Next. Ack may be called from another one, so
// it only records the position and wakes Next, which sends it: two
// goroutines writing to one connection would interleave their bytes.
// Close sends the last acknowledged position before it closes the
// connection.
type stream struct {
	conn      *pgconn.PgConn
	relations map[uint32]*pglogrepl.RelationMessage
	types     *pgtype.Map

	recv sync.Mutex // held by Next while it uses the connection

	mu     sync.Mutex
	acked  uint64             // highest position acknowledged
	sent   uint64             // highest position reported to the server
	wake   context.CancelFunc // interrupts a blocked read, while Next reads
	closed bool

	nextStatus time.Time
}

var errStreamClosed = errors.New("drops/pgxdriver: replication stream is closed")

// Next implements [pg.ReplicationStream].
func (s *stream) Next(ctx context.Context) (pg.Message, error) {
	s.recv.Lock()
	defer s.recv.Unlock()
	for {
		s.mu.Lock()
		closed, due := s.closed, s.acked > s.sent || !time.Now().Before(s.nextStatus)
		s.mu.Unlock()
		if closed {
			return pg.Message{}, errStreamClosed
		}
		if due {
			if err := s.sendStatus(ctx); err != nil {
				return pg.Message{}, err
			}
		}

		rctx, cancel := context.WithDeadline(ctx, s.nextStatus)
		s.mu.Lock()
		s.wake = cancel
		s.mu.Unlock()
		raw, err := s.conn.ReceiveMessage(rctx)
		s.mu.Lock()
		s.wake = nil
		s.mu.Unlock()
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return pg.Message{}, ctx.Err()
			}
			if pgconn.Timeout(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				continue // status due, Ack, or Close
			}
			return pg.Message{}, err
		}

		switch msg := raw.(type) {
		case *pgproto3.ErrorResponse:
			return pg.Message{}, pgconn.ErrorResponseToPgError(msg)
		case *pgproto3.CopyDone:
			return pg.Message{}, errStreamClosed
		case *pgproto3.CopyData:
			if len(msg.Data) == 0 {
				continue
			}
			switch msg.Data[0] {
			case pglogrepl.PrimaryKeepaliveMessageByteID:
				ka, err := pglogrepl.ParsePrimaryKeepaliveMessage(msg.Data[1:])
				if err != nil {
					return pg.Message{}, err
				}
				if ka.ReplyRequested {
					if err := s.sendStatus(ctx); err != nil {
						return pg.Message{}, err
					}
				}
				return pg.Message{Kind: pg.MessageKeepalive, LSN: uint64(ka.ServerWALEnd), CommitTime: ka.ServerTime}, nil
			case pglogrepl.XLogDataByteID:
				xld, err := pglogrepl.ParseXLogData(msg.Data[1:])
				if err != nil {
					return pg.Message{}, err
				}
				m, ok, err := s.decode(xld)
				if err != nil {
					return pg.Message{}, err
				}
				if ok {
					return m, nil
				}
			}
		}
	}
}

// decode turns one pgoutput message into a [pg.Message]. ok is false
// for the messages that only update decoder state.
func (s *stream) decode(xld pglogrepl.XLogData) (pg.Message, bool, error) {
	lm, err := pglogrepl.Parse(xld.WALData)
	if err != nil {
		return pg.Message{}, false, fmt.Errorf("drops/pgxdriver: decode pgoutput at %s: %w", pg.FormatLSN(uint64(xld.WALStart)), err)
	}
	lsn := uint64(xld.WALStart)
	switch m := lm.(type) {
	case *pglogrepl.RelationMessage:
		s.relations[m.RelationID] = m
		return pg.Message{}, false, nil
	case *pglogrepl.BeginMessage:
		return pg.Message{Kind: pg.MessageBegin, LSN: uint64(m.FinalLSN), XID: m.Xid, CommitTime: m.CommitTime}, true, nil
	case *pglogrepl.CommitMessage:
		return pg.Message{Kind: pg.MessageCommit, LSN: uint64(m.TransactionEndLSN), CommitTime: m.CommitTime}, true, nil
	case *pglogrepl.InsertMessage:
		rel, err := s.relation(m.RelationID, lsn)
		if err != nil {
			return pg.Message{}, false, err
		}
		row, err := s.tuple(rel, m.Tuple)
		if err != nil {
			return pg.Message{}, false, err
		}
		return change(rel, lsn, pg.OpInsert, row, nil), true, nil
	case *pglogrepl.UpdateMessage:
		rel, err := s.relation(m.RelationID, lsn)
		if err != nil {
			return pg.Message{}, false, err
		}
		row, err := s.tuple(rel, m.NewTuple)
		if err != nil {
			return pg.Message{}, false, err
		}
		old, err := s.tuple(rel, m.OldTuple)
		if err != nil {
			return pg.Message{}, false, err
		}
		// Under REPLICA IDENTITY FULL the old row may hold what the
		// new one leaves out.
		for name, v := range row {
			if pg.IsUnchanged(v) {
				if ov, ok := old[name]; ok && !pg.IsUnchanged(ov) {
					row[name] = ov
				}
			}
		}
		return change(rel, lsn, pg.OpUpdate, row, old), true, nil
	case *pglogrepl.DeleteMessage:
		rel, err := s.relation(m.RelationID, lsn)
		if err != nil {
			return pg.Message{}, false, err
		}
		old, err := s.tuple(rel, m.OldTuple)
		if err != nil {
			return pg.Message{}, false, err
		}
		return change(rel, lsn, pg.OpDelete, nil, old), true, nil
	case *pglogrepl.TruncateMessage:
		return pg.Message{}, false, fmt.Errorf("drops/pgxdriver: TRUNCATE at %s cannot be mirrored as row changes; create the publication WITH (publish = 'insert, update, delete')",
			pg.FormatLSN(lsn))
	default:
		// Type, origin and logical decoding messages carry no rows.
		return pg.Message{}, false, nil
	}
}

func (s *stream) relation(id uint32, lsn uint64) (*pglogrepl.RelationMessage, error) {
	rel, ok := s.relations[id]
	if !ok {
		return nil, fmt.Errorf("drops/pgxdriver: change at %s for relation %d, which was never described", pg.FormatLSN(lsn), id)
	}
	return rel, nil
}

func change(rel *pglogrepl.RelationMessage, lsn uint64, op pg.ChangeOp, row, old map[string]any) pg.Message {
	return pg.Message{Kind: pg.MessageChange, LSN: lsn, Schema: rel.Namespace, Table: rel.RelationName, Op: op, New: row, Old: old}
}

// tuple decodes a row. A nil tuple is a nil row.
func (s *stream) tuple(rel *pglogrepl.RelationMessage, t *pglogrepl.TupleData) (map[string]any, error) {
	if t == nil {
		return nil, nil
	}
	if len(t.Columns) > len(rel.Columns) {
		return nil, fmt.Errorf("drops/pgxdriver: %s.%s: row has %d columns, relation has %d", rel.Namespace, rel.RelationName, len(t.Columns), len(rel.Columns))
	}
	row := make(map[string]any, len(t.Columns))
	for i, c := range t.Columns {
		col := rel.Columns[i]
		switch c.DataType {
		case pglogrepl.TupleDataTypeNull:
			row[col.Name] = nil
		case pglogrepl.TupleDataTypeToast:
			row[col.Name] = pg.Unchanged
		case pglogrepl.TupleDataTypeText:
			v, err := s.text(col.DataType, c.Data)
			if err != nil {
				return nil, fmt.Errorf("drops/pgxdriver: %s.%s column %q: %w", rel.Namespace, rel.RelationName, col.Name, err)
			}
			row[col.Name] = v
		case pglogrepl.TupleDataTypeBinary:
			row[col.Name] = append([]byte(nil), c.Data...)
		default:
			return nil, fmt.Errorf("drops/pgxdriver: %s.%s column %q: unknown tuple data kind %q", rel.Namespace, rel.RelationName, col.Name, c.DataType)
		}
	}
	return row, nil
}

// text decodes a value in PostgreSQL text form. Only the types whose
// Go form is unambiguous are converted; the rest stay text.
func (s *stream) text(oid uint32, data []byte) (any, error) {
	str := string(data)
	switch oid {
	case pgtype.BoolOID:
		return str == "t", nil
	case pgtype.Int2OID:
		n, err := strconv.ParseInt(str, 10, 16)
		return int16(n), err
	case pgtype.Int4OID:
		n, err := strconv.ParseInt(str, 10, 32)
		return int32(n), err
	case pgtype.Int8OID:
		return strconv.ParseInt(str, 10, 64)
	case pgtype.Float4OID:
		f, err := strconv.ParseFloat(str, 32)
		return float32(f), err
	case pgtype.Float8OID:
		return strconv.ParseFloat(str, 64)
	case pgtype.ByteaOID:
		if strings.HasPrefix(str, `\x`) {
			return hex.DecodeString(str[2:])
		}
		return data, nil
	case pgtype.TimestamptzOID:
		var t pgtype.Timestamptz
		if err := s.types.Scan(oid, pgtype.TextFormatCode, data, &t); err != nil || t.InfinityModifier != pgtype.Finite {
			return str, nil // infinity has no time.Time
		}
		return t.Time, nil
	case pgtype.TimestampOID:
		var t pgtype.Timestamp
		if err := s.types.Scan(oid, pgtype.TextFormatCode, data, &t); err != nil || t.InfinityModifier != pgtype.Finite {
			return str, nil
		}
		return t.Time, nil
	case pgtype.DateOID:
		var d pgtype.Date
		if err := s.types.Scan(oid, pgtype.TextFormatCode, data, &d); err != nil || d.InfinityModifier != pgtype.Finite {
			return str, nil
		}
		return d.Time, nil
	}
	return str, nil
}

// sendStatus reports the acknowledged position. Only Next and Close
// call it, and never at the same time.
func (s *stream) sendStatus(ctx context.Context) error {
	s.mu.Lock()
	acked := s.acked
	s.mu.Unlock()
	err := pglogrepl.SendStandbyStatusUpdate(ctx, s.conn, pglogrepl.StandbyStatusUpdate{
		WALWritePosition: pglogrepl.LSN(acked),
		WALFlushPosition: pglogrepl.LSN(acked),
		WALApplyPosition: pglogrepl.LSN(acked),
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	if acked > s.sent {
		s.sent = acked
	}
	s.nextStatus = time.Now().Add(statusInterval)
	s.mu.Unlock()
	return nil
}

// Ack implements [pg.ReplicationStream]. The position reaches the
// server on the next turn of Next, or at Close.
func (s *stream) Ack(_ context.Context, lsn uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errStreamClosed
	}
	if lsn > s.acked {
		s.acked = lsn
		if s.wake != nil {
			s.wake()
		}
	}
	return nil
}

// Close implements [pg.ReplicationStream]. It reports the last
// acknowledged position, then closes the connection.
func (s *stream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.wake != nil {
		s.wake()
	}
	s.mu.Unlock()

	s.recv.Lock() // wait for Next to leave the connection
	defer s.recv.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var errs []error
	s.mu.Lock()
	pending := s.acked > s.sent
	s.mu.Unlock()
	if pending {
		errs = append(errs, s.sendStatus(ctx))
	}
	errs = append(errs, s.conn.Close(ctx))
	return errors.Join(errs...)
}
