package olap

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Each partition starts with a fixed array of bucket heads. A bucket links
// distinct keys. Each key links its values in insertion order. Offsets are
// absolute, with zero reserved for the end of a chain. All indexes live on
// disk, so the number of open files and in-memory handles is bounded.
const (
	partitionCount   = 32
	bucketCount      = 4096
	indexBytes       = bucketCount * 8
	keyBytes         = 24 + sha256.Size
	valueHeaderBytes = 16
)

type partition struct {
	file *os.File
	disk *workspace
	size int64
}

func (w *workspace) openPartition(id int) (*partition, error) {
	if p := w.files[id]; p != nil {
		return p, nil
	}
	if err := w.reserve(indexBytes); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(w.dir, fmt.Sprintf("part-%02d", id)), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	p := &partition{file: f, disk: w, size: indexBytes}
	w.files[id] = p
	w.op.stats.SpillFiles++
	if err := f.Truncate(indexBytes); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *partition) read(at int64, buf []byte) error {
	if at < 0 || int64(len(buf)) > p.size-at {
		return io.ErrUnexpectedEOF
	}
	n, err := p.file.ReadAt(buf, at)
	p.disk.op.stats.ReadOps++
	p.disk.op.stats.BytesRead += int64(n)
	return err
}

func (p *partition) write(at int64, buf []byte) error {
	n, err := p.file.WriteAt(buf, at)
	p.disk.op.stats.WriteOps++
	p.disk.op.stats.BytesWritten += int64(n)
	return err
}

func (p *partition) append(data []byte) (int64, error) {
	size := int64(len(data))
	if err := p.disk.reserve(size); err != nil {
		return 0, err
	}
	at := p.size
	if err := p.write(at, data); err != nil {
		return 0, err
	}
	p.size += size
	return at, nil
}

func (p *partition) link(at, target int64) error {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(target))
	return p.write(at, buf[:])
}

type chain struct {
	part                        *partition
	hash                        [sha256.Size]byte
	slot, at, next, first, last int64
}

func (p *partition) readChain(at int64) (chain, error) {
	var buf [keyBytes]byte
	if err := p.read(at, buf[:]); err != nil {
		return chain{}, err
	}
	c := chain{part: p, at: at, next: int64(binary.LittleEndian.Uint64(buf[:8])), first: int64(binary.LittleEndian.Uint64(buf[8:16])), last: int64(binary.LittleEndian.Uint64(buf[16:24]))}
	copy(c.hash[:], buf[24:])
	return c, nil
}

func lookup[K comparable](w *workspace, key K, create bool) (chain, error) {
	data, err := encode(key)
	if err != nil {
		return chain{}, err
	}
	hash := sha256.Sum256(data)
	id := int(hash[0]) % partitionCount
	p := w.files[id]
	if p == nil {
		if !create {
			return chain{}, nil
		}
		p, err = w.openPartition(id)
		if err != nil {
			return chain{}, err
		}
	}
	slot := int64(binary.LittleEndian.Uint16(hash[1:3])%bucketCount) * 8
	var head [8]byte
	if err := p.read(slot, head[:]); err != nil {
		return chain{}, err
	}
	first := int64(binary.LittleEndian.Uint64(head[:]))
	for at := first; at != 0; {
		c, err := p.readChain(at)
		if err != nil {
			return chain{}, err
		}
		if c.hash == hash {
			return c, nil
		}
		at = c.next
	}
	return chain{part: p, hash: hash, slot: slot, next: first}, nil
}

// New keys are published only after the record is complete. A duplicate
// join key appends a value and links the old tail, preserving input order.
func (c chain) put(data []byte, duplicate bool) error {
	p := c.part
	if c.at != 0 && !duplicate {
		var header [valueHeaderBytes]byte
		if err := p.read(c.first, header[:]); err != nil {
			return err
		}
		if uint64(len(data)) <= binary.LittleEndian.Uint64(header[8:]) {
			return p.write(c.first, valueRecord(data))
		}
	}
	if c.at == 0 {
		buf := make([]byte, keyBytes+valueHeaderBytes+len(data))
		offset := uint64(p.size + keyBytes)
		binary.LittleEndian.PutUint64(buf[:8], uint64(c.next))
		binary.LittleEndian.PutUint64(buf[8:16], offset)
		binary.LittleEndian.PutUint64(buf[16:24], offset)
		copy(buf[24:keyBytes], c.hash[:])
		binary.LittleEndian.PutUint64(buf[keyBytes+8:], uint64(len(data)))
		copy(buf[keyBytes+valueHeaderBytes:], data)
		at, err := p.append(buf)
		if err != nil {
			return err
		}
		return p.link(c.slot, at)
	}
	at, err := p.append(valueRecord(data))
	if err != nil {
		return err
	}
	if duplicate {
		if err := p.link(c.last, at); err != nil {
			return err
		}
		return p.link(c.at+16, at)
	}
	// An aggregate has one live value. Growing the payload replaces it.
	var offsets [16]byte
	binary.LittleEndian.PutUint64(offsets[:8], uint64(at))
	binary.LittleEndian.PutUint64(offsets[8:], uint64(at))
	return p.write(c.at+8, offsets[:])
}

func valueRecord(data []byte) []byte {
	buf := make([]byte, valueHeaderBytes+len(data))
	binary.LittleEndian.PutUint64(buf[8:], uint64(len(data)))
	copy(buf[valueHeaderBytes:], data)
	return buf
}

func (p *partition) value(at int64) ([]byte, int64, error) {
	var header [valueHeaderBytes]byte
	if err := p.read(at, header[:]); err != nil {
		return nil, 0, err
	}
	n := int64(binary.LittleEndian.Uint64(header[8:]))
	if n < 0 || n > p.size-at-valueHeaderBytes {
		return nil, 0, io.ErrUnexpectedEOF
	}
	data := make([]byte, n)
	if err := p.read(at+valueHeaderBytes, data); err != nil {
		return nil, 0, err
	}
	return data, int64(binary.LittleEndian.Uint64(header[:8])), nil
}

// Walk only live groups. Old payloads replaced by a larger accumulator
// remain charged to the disk budget until the workspace is removed.
func (w *workspace) walk(ctx context.Context, visit func([]byte) error) error {
	var index [indexBytes]byte
	for _, p := range w.files {
		if p == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.read(0, index[:]); err != nil {
			return err
		}
		for slot := 0; slot < len(index); slot += 8 {
			for at := int64(binary.LittleEndian.Uint64(index[slot:])); at != 0; {
				if err := ctx.Err(); err != nil {
					return err
				}
				c, err := p.readChain(at)
				if err != nil {
					return err
				}
				data, _, err := p.value(c.first)
				if err != nil {
					return err
				}
				if err := visit(data); err != nil {
					return err
				}
				at = c.next
			}
		}
	}
	return nil
}
