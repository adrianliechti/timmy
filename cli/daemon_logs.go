package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// containerOutput is where a container's output goes: to the clients that
// are attached, as it comes, and line by line to its log. The log is a file
// of records, each a line of one stream with its time. When it reaches its
// size it becomes the older file, which the next one replaces in turn.
type containerOutput struct {
	mu      sync.Mutex
	path    string // The log; path + ".1" is the older one.
	max     int64
	file    *os.File
	size    int64
	turns   int           // How often the log was replaced.
	changed chan struct{} // Closed when a record is added or the log replaced.
	partial [3][]byte     // A line that has not ended yet, of each stream.
	clients map[*attachment]struct{}
}

// An attachment is a client that receives a container's output as it comes,
// until the run ends or a write fails.
type attachment struct {
	stdout, stderr io.Writer // Nil for a stream that it does not take.
	done           chan struct{}
	once           sync.Once
}

func (a *attachment) end() { a.once.Do(func() { close(a.done) }) }

// logRecordHeader is the stream, the time in nanoseconds since 1970, and the
// length of the data that follows.
const logRecordHeader = 1 + 8 + 4

// maxLogLine is the longest part of a line that a record holds.
const maxLogLine = 16 << 10

type logRecord struct {
	stream byte
	time   time.Time
	data   []byte
}

func openOutput(path string, max int64) (*containerOutput, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &containerOutput{path: path, max: max, file: f, size: info.Size(), changed: make(chan struct{}), clients: map[*attachment]struct{}{}}, nil
}

func (o *containerOutput) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.file != nil {
		o.file.Close()
		o.file = nil
	}
}

// writer is what the container writes to one stream.
func (o *containerOutput) writer(stream byte) io.Writer {
	return outputStream{o, stream}
}

type outputStream struct {
	o      *containerOutput
	stream byte
}

func (s outputStream) Write(p []byte) (int, error) {
	o := s.o
	o.mu.Lock()
	defer o.mu.Unlock()
	for a := range o.clients {
		w := a.stdout
		if s.stream == streamStderr {
			w = a.stderr
		}
		if w == nil {
			continue
		}
		if _, err := w.Write(p); err != nil {
			delete(o.clients, a)
			a.end()
		}
	}
	buf := append(o.partial[s.stream], p...)
	for len(buf) > 0 {
		end := bytes.IndexByte(buf, '\n') + 1
		if end == 0 {
			if len(buf) < maxLogLine {
				break
			}
			end = maxLogLine
		}
		o.record(s.stream, buf[:end])
		buf = buf[end:]
	}
	o.partial[s.stream] = append(o.partial[s.stream][:0], buf...)
	return len(p), nil
}

// flush logs the lines that have not ended. The caller holds the lock.
func (o *containerOutput) flushLocked() {
	for stream, buf := range o.partial {
		if len(buf) > 0 {
			o.record(byte(stream), buf)
			o.partial[stream] = nil
		}
	}
}

// record adds a record to the log, which the caller has locked.
func (o *containerOutput) record(stream byte, data []byte) {
	if o.file == nil {
		return
	}
	if o.size > 0 && o.size+int64(len(data)) > o.max {
		o.file.Close()
		os.Rename(o.path, o.path+".1")
		f, err := os.OpenFile(o.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0600)
		if err != nil {
			o.file = nil
			return
		}
		o.file, o.size = f, 0
		o.turns++
	}
	record := make([]byte, logRecordHeader+len(data))
	record[0] = stream
	binary.BigEndian.PutUint64(record[1:], uint64(time.Now().UnixNano()))
	binary.BigEndian.PutUint32(record[9:], uint32(len(data)))
	copy(record[logRecordHeader:], data)
	n, _ := o.file.Write(record)
	o.size += int64(n)
	close(o.changed)
	o.changed = make(chan struct{})
}

// attach adds a client, which then receives the output that follows.
func (o *containerOutput) attach(a *attachment) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.clients[a] = struct{}{}
}

func (o *containerOutput) detach(a *attachment) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.clients, a)
	a.end()
}

// endRun logs what is left of the output of a run that has ended, and ends
// the attachments, which do not outlast it.
func (o *containerOutput) endRun() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.flushLocked()
	for a := range o.clients {
		delete(o.clients, a)
		a.end()
	}
	close(o.changed)
	o.changed = make(chan struct{})
}

// logOptions say which records read passes on.
type logOptions struct {
	since, until time.Time
	tail         int // The last records only, or all for a negative number.
	// follow keeps reading until running is closed, or the context ends.
	follow  bool
	running <-chan struct{}
}

// read passes the records of the log to emit, in their order.
func (o *containerOutput) read(ctx context.Context, opts logOptions, emit func(logRecord) error) error {
	o.mu.Lock()
	turns := o.turns
	older, _ := os.Open(o.path + ".1")
	current, err := os.Open(o.path)
	o.mu.Unlock()
	if older != nil {
		defer older.Close()
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { current.Close() }()
	pass := func(r logRecord) error {
		if (!opts.since.IsZero() && r.time.Before(opts.since)) || (!opts.until.IsZero() && r.time.After(opts.until)) {
			return nil
		}
		return emit(r)
	}
	var offset int64
	if opts.tail >= 0 {
		var last []logRecord
		keep := func(r logRecord) error {
			if (!opts.since.IsZero() && r.time.Before(opts.since)) || (!opts.until.IsZero() && r.time.After(opts.until)) {
				return nil
			}
			last = append(last, r)
			if len(last) > opts.tail {
				last = last[1:]
			}
			return nil
		}
		if older != nil {
			readRecords(older, 0, keep)
		}
		offset = readRecords(current, 0, keep)
		for _, r := range last {
			if err := emit(r); err != nil {
				return err
			}
		}
	} else {
		if older != nil {
			if _, err := readRecordsErr(older, 0, pass); err != nil {
				return err
			}
		}
		if offset, err = readRecordsErr(current, 0, pass); err != nil {
			return err
		}
	}
	if !opts.follow {
		return nil
	}
	for {
		o.mu.Lock()
		changed, now := o.changed, o.turns
		o.mu.Unlock()
		// What came before the log was replaced is all in this file.
		if offset, err = readRecordsErr(current, offset, pass); err != nil {
			return err
		}
		if now != turns {
			next, err := os.Open(o.path)
			if err != nil {
				return err
			}
			current.Close()
			current, offset, turns = next, 0, now
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-opts.running:
			// The last records of the run came before it ended.
			_, err := readRecordsErr(current, offset, pass)
			return err
		case <-changed:
		}
	}
}

// readRecords passes the whole records of f from offset on, and returns
// where the next one starts.
func readRecords(f *os.File, offset int64, emit func(logRecord) error) int64 {
	offset, _ = readRecordsErr(f, offset, emit)
	return offset
}

func readRecordsErr(f *os.File, offset int64, emit func(logRecord) error) (int64, error) {
	var header [logRecordHeader]byte
	for {
		if _, err := f.ReadAt(header[:], offset); err != nil {
			return offset, nil
		}
		size := int64(binary.BigEndian.Uint32(header[9:]))
		data := make([]byte, size)
		if _, err := f.ReadAt(data, offset+logRecordHeader); err != nil {
			// A record that is being written.
			return offset, nil
		}
		r := logRecord{stream: header[0], time: time.Unix(0, int64(binary.BigEndian.Uint64(header[1:]))), data: data}
		if err := emit(r); err != nil {
			return offset, err
		}
		offset += logRecordHeader + size
	}
}
