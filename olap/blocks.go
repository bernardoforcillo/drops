package olap

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"
)

// A block log is append-only. A reader sees a fixed prefix even when
// the aggregate appends overflow records for its next pass.
type blockLog struct {
	disk   *workspace
	file   *os.File
	writer *bufio.Writer
	size   int64
}

func (log *blockLog) Write(data []byte) (int, error) {
	n, err := log.file.Write(data)
	log.disk.op.stats.WriteOps++
	log.disk.op.stats.BytesWritten += int64(n)
	return n, err
}

type blockReader struct {
	io.Reader
	op *operator
}

func (r blockReader) Read(data []byte) (int, error) {
	n, err := r.Reader.Read(data)
	if n > 0 {
		r.op.stats.ReadOps++
		r.op.stats.BytesRead += int64(n)
	}
	return n, err
}

type blockSet [partitionCount]*blockLog

func blockID[K comparable](key K) (int, error) {
	var raw [8]byte
	switch k := any(key).(type) {
	case int:
		binary.LittleEndian.PutUint64(raw[:], uint64(k))
		return int(sha256.Sum256(raw[:])[0]) % partitionCount, nil
	case int64:
		binary.LittleEndian.PutUint64(raw[:], uint64(k))
		return int(sha256.Sum256(raw[:])[0]) % partitionCount, nil
	case string:
		if !utf8.ValidString(k) {
			return 0, ErrSpillValue
		}
		return int(sha256.Sum256([]byte(k))[0]) % partitionCount, nil
	}
	data, err := encode(key)
	if err != nil {
		return 0, err
	}
	return int(sha256.Sum256(data)[0]) % partitionCount, nil
}

func (set *blockSet) open(disk *workspace, id int, prefix string) (*blockLog, error) {
	if log := set[id]; log != nil {
		return log, nil
	}
	file, err := os.OpenFile(filepath.Join(disk.dir, fmt.Sprintf("%s-%02d", prefix, id)), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	disk.op.stats.SpillFiles++
	size := min(int64(64<<10), max(16, disk.op.budget.MemoryBytes/(partitionCount*8)))
	log := &blockLog{disk: disk, file: file}
	log.writer = bufio.NewWriterSize(log, int(size))
	set[id] = log
	return log, nil
}

func (set *blockSet) close() error {
	var err error
	for _, log := range set {
		if log != nil {
			err = errors.Join(err, log.file.Close())
		}
	}
	return err
}

func writeBlock[T any](log *blockLog, entry T) error {
	data, err := blockValue(entry)
	if err != nil {
		return err
	}
	return log.append(data)
}

func (log *blockLog) append(data []byte) error {
	n := int64(len(data) + 1)
	if err := log.disk.reserve(n); err != nil {
		return err
	}
	if _, err := log.writer.Write(data); err != nil {
		return err
	}
	if err := log.writer.WriteByte('\n'); err != nil {
		return err
	}
	log.size += n
	return nil
}

func (log *blockLog) flush() error {
	return log.writer.Flush()
}

func scanBlocks[T any](ctx context.Context, log *blockLog, start int64, visit func(T, int) error) error {
	if err := log.flush(); err != nil {
		return err
	}
	section := io.NewSectionReader(log.file, start, log.size-start)
	reader := bufio.NewReaderSize(blockReader{section, log.disk.op}, log.writer.Size())
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// Only oversized records need a copy. The slice returned by
			// ReadSlice is invalidated on the next read.
			data = append([]byte(nil), data...)
			var tail []byte
			tail, err = reader.ReadBytes('\n')
			data = append(data, tail...)
		}
		if errors.Is(err, io.EOF) && len(data) == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		var entry T
		if err := json.Unmarshal(data, &entry); err != nil {
			return err
		}
		if err := visit(entry, len(data)-1); err != nil {
			return err
		}
	}
}
