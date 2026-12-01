package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// StateFile, in the session dir, is where a session's shipping state is kept: how far the transcript file was read and
// shipped, the last seq collie acked and the batch on its way (already redacted). Never the session token.
const StateFile = "transcript.json"

// Batch limits of POST /machine/v1/sessions/:id/transcript: at most 500 events and 256 KB per request. MaxBytes keeps
// some room under the limit for the request's envelope.
const (
	MaxEvents = 500
	MaxBytes  = 250 * 1024
)

// keepStarts is how many recent batches' start positions are kept, to resend from one collie says it is missing.
const keepStarts = 512

// Poster is the transcript endpoint of collie's machine API (machine.Client.PostTranscript).
type Poster interface {
	PostTranscript(ctx context.Context, sessionID, seq int64, events any) (int64, error)
}

// Position is a point in the transcript file: the byte offset of a line and how many of that line's events come
// before it (an offset at a line's start with Skip 0 is the line's start).
type Position struct {
	Offset int64 `json:"offset"`
	Skip   int   `json:"skip,omitempty"`
}

type batch struct {
	Seq    int64    `json:"seq"`
	Start  Position `json:"start"`
	End    Position `json:"end"`
	Events []Event  `json:"events"`
}

type batchStart struct {
	Seq   int64    `json:"seq"`
	Start Position `json:"start"`
}

type state struct {
	// Path is the transcript file, once found.
	Path string `json:"path,omitempty"`
	// Pos is where the events not shipped yet start: every event before it is acked or in Pending.
	Pos   Position `json:"pos"`
	Acked int64    `json:"acked_seq"`
	// Gone means collie takes no more of this session's transcript (410).
	Gone    bool         `json:"gone,omitempty"`
	Starts  []batchStart `json:"starts,omitempty"`
	Pending *batch       `json:"pending,omitempty"`
}

type buffered struct {
	event Event
	after Position // the position right after the event
	size  int      // its JSON size
}

type closeReq struct {
	state    string
	deadline time.Time
}

// Shipper ships one session's transcript to collie: it follows the agent's transcript file, turns new lines into
// events (Adapter), redacts them (Redactor) and posts them in ordered batches of at most MaxEvents events and MaxBytes,
// at least every FlushEvery while events arrive. Only one batch is on its way at a time, and it is saved (StateFile)
// before it is sent: after a restart the same batch is sent again with the same seq, so collie stores every event once.
// Failing to ship never touches the agent: errors are logged and retried with backoff.
type Shipper struct {
	SessionID int64
	// Dir is the session dir, where StateFile is kept.
	Dir string
	// Locate returns the transcript file's path, or "" while it does not exist yet. Called until it finds one.
	Locate     func() string
	NewAdapter func() Adapter
	Redactor   *Redactor
	API        Poster
	Logf       func(format string, args ...any)
	// Poll is how often the file is read (default 500ms), FlushEvery the longest an event waits for its batch (default
	// 2s), RetryMin and RetryMax the backoff between failed posts (default 1s to 30s).
	Poll, FlushEvery, RetryMin, RetryMax time.Duration

	st       state
	adapter  Adapter
	readPos  Position
	buf      []buffered
	bufBytes int
	oldest   time.Time // when the oldest buffered event was buffered
	stopped  bool
	failures int

	ctx     context.Context
	cancel  context.CancelFunc
	closeCh chan closeReq
	done    chan struct{}
}

// Start loads what a previous run left (StateFile), buffers a lifecycle event in state (started, or resumed: after
// what the agent wrote before collie-agent stopped) and follows the transcript in the background.
func (s *Shipper) Start(state string) {
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.closeCh = make(chan closeReq)
	s.done = make(chan struct{})
	if !s.begin(state) {
		s.cancel()
		close(s.done)
		return
	}
	go s.run()
}

// begin is the start of Start. It reports false when there is nothing to ship.
func (s *Shipper) begin(lifecycle string) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			s.logf("not shipping: %v", r)
			ok = false
		}
	}()
	if err := s.load(); err != nil {
		s.logf("its saved state cannot be read, starting over: %v", err)
	}
	if s.st.Gone {
		return false
	}
	s.adapter = s.NewAdapter()
	s.readPos = s.st.Pos
	if lifecycle != Started {
		for s.read() {
		}
	}
	s.push(LifecycleEvent(lifecycle, ""))
	return true
}

// Close adds a lifecycle event in state (finished, suspended), ships what is left of the transcript and stops, giving
// up after timeout: what was not shipped by then stays saved for the next run (a suspended session) or is dropped.
func (s *Shipper) Close(state string, timeout time.Duration) {
	if s == nil || s.done == nil {
		return
	}
	select {
	case s.closeCh <- closeReq{state: state, deadline: time.Now().Add(timeout)}:
	case <-s.done:
		return
	}
	select {
	case <-s.done:
	case <-time.After(timeout + time.Second):
		s.cancel()
		<-s.done
	}
}

func (s *Shipper) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf("session %d: transcript: "+format, append([]any{s.SessionID}, args...)...)
	}
}

func dur(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (s *Shipper) run() {
	defer close(s.done)
	defer s.cancel()
	defer func() {
		if r := recover(); r != nil {
			s.logf("stopped shipping: %v", r)
		}
	}()
	var (
		closing *closeReq
		backoff time.Duration // the last wait after a failed post
		nextTry time.Time     // when the pending batch may be sent again
	)
	for {
		if s.st.Gone || s.stopped {
			return
		}
		if closing != nil && !time.Now().Before(closing.deadline) {
			s.save()
			return
		}
		s.read()
		if s.st.Pending == nil {
			s.cut(closing != nil)
		}
		switch {
		case s.st.Pending != nil && !time.Now().Before(nextTry):
			if s.sendBefore(closing) {
				backoff, nextTry = 0, time.Time{}
				continue
			}
			backoff = min(max(dur(s.RetryMin, time.Second), backoff*2), dur(s.RetryMax, 30*time.Second))
			if closing != nil {
				backoff = min(backoff, 500*time.Millisecond)
			}
			nextTry = time.Now().Add(backoff)
		case s.st.Pending == nil && closing != nil:
			return // everything is shipped
		}
		wait := dur(s.Poll, 500*time.Millisecond)
		if until := time.Until(nextTry); !nextTry.IsZero() && until < wait {
			wait = max(until, time.Millisecond)
		}
		t := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			t.Stop()
			return
		case req := <-s.closeCh:
			t.Stop()
			// Everything the agent wrote comes before the lifecycle event.
			for s.read() {
			}
			s.push(LifecycleEvent(req.state, ""))
			closing = &req
			nextTry = time.Time{}
		case <-t.C:
		}
	}
}

// sendBefore posts the pending batch, within the close deadline while closing.
func (s *Shipper) sendBefore(closing *closeReq) bool {
	ctx := s.ctx
	if closing != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(s.ctx, closing.deadline)
		defer cancel()
	}
	return s.send(ctx)
}

// read reads the complete lines added to the transcript since the last read, as events into the buffer. It reports
// whether it read anything. A partial last line is left for the next read.
func (s *Shipper) read() bool {
	if s.st.Path == "" {
		if s.Locate == nil {
			return false
		}
		if s.st.Path = s.Locate(); s.st.Path == "" {
			return false
		}
	}
	f, err := os.Open(s.st.Path)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() <= s.readPos.Offset {
		return false
	}
	if _, err := f.Seek(s.readPos.Offset, 0); err != nil {
		return false
	}
	r := bufio.NewReaderSize(f, 64*1024)
	progress := false
	for n := 0; len(s.buf) < 4*MaxEvents && n < 8<<20; {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break // a partial line: the agent is still writing it
		}
		start, end := s.readPos.Offset, s.readPos.Offset+int64(len(line))
		events := s.adapter.Parse(bytes.TrimRight(line, "\r\n"))
		for i := s.readPos.Skip; i < len(events); i++ {
			s.readPos = Position{Offset: start, Skip: i + 1}
			if i == len(events)-1 {
				s.readPos = Position{Offset: end}
			}
			s.push(s.Redactor.Prepare(events[i]))
		}
		s.readPos = Position{Offset: end}
		if len(s.buf) == 0 && s.st.Pending == nil {
			s.st.Pos = s.readPos // nothing waits: no need to read these lines again
		}
		n += len(line)
		progress = true
	}
	return progress
}

// push buffers an event that ends at the current read position.
func (s *Shipper) push(e Event) {
	b, err := json.Marshal(e)
	if err != nil {
		s.logf("dropping an event that cannot be encoded: %v", err)
		return
	}
	if len(s.buf) == 0 {
		s.oldest = time.Now()
	}
	s.buf = append(s.buf, buffered{event: e, after: s.readPos, size: len(b)})
	s.bufBytes += len(b) + 1
}

// cut makes the next batch out of the buffer, when it is full, its oldest event has waited FlushEvery or force, and
// saves it before it is sent.
func (s *Shipper) cut(force bool) {
	if len(s.buf) == 0 {
		return
	}
	full := len(s.buf) >= MaxEvents || s.bufBytes >= MaxBytes
	if !force && !full && time.Since(s.oldest) < dur(s.FlushEvery, 2*time.Second) {
		return
	}
	n, size := 0, 0
	for n < len(s.buf) && n < MaxEvents {
		if n > 0 && size+s.buf[n].size+1 > MaxBytes {
			break
		}
		size += s.buf[n].size + 1
		n++
	}
	b := &batch{Seq: s.st.Acked + 1, Start: s.st.Pos, End: s.buf[n-1].after}
	for _, x := range s.buf[:n] {
		b.Events = append(b.Events, x.event)
	}
	if n == len(s.buf) {
		b.End = s.readPos // past the lines with no events after the last one too
	}
	s.buf = s.buf[n:]
	s.bufBytes -= size
	if len(s.buf) == 0 {
		s.buf, s.bufBytes = nil, 0
	}
	s.st.Pending, s.st.Pos = b, b.End
	starts := s.st.Starts[:0]
	for _, st := range s.st.Starts {
		if st.Seq < b.Seq {
			starts = append(starts, st)
		}
	}
	s.st.Starts = append(starts, batchStart{Seq: b.Seq, Start: b.Start})
	if len(s.st.Starts) > keepStarts {
		s.st.Starts = s.st.Starts[len(s.st.Starts)-keepStarts:]
	}
	s.save()
}

// send posts the pending batch. It reports false when it should be retried later.
func (s *Shipper) send(ctx context.Context) bool {
	p := s.st.Pending
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	acked, err := s.API.PostTranscript(c, s.SessionID, p.Seq, p.Events)
	cancel()
	var gap *machine.TranscriptGap
	switch {
	case err == nil && acked >= p.Seq:
		if acked > p.Seq {
			s.logf("collie already holds batches up to %d (sent %d)", acked, p.Seq)
		}
		s.st.Acked, s.st.Pending, s.failures = acked, nil, 0
		s.save()
		return true
	case err == nil:
		err = fmt.Errorf("collie acked %d for batch %d", acked, p.Seq)
	case errors.As(err, &gap):
		s.rewind(gap.Acked)
		return true
	case errors.Is(err, machine.ErrGone):
		s.logf("collie takes no more of this session's transcript: %v", err)
		s.st.Gone, s.st.Pending = true, nil
		s.save()
		return true
	case errors.Is(err, machine.ErrRevoked):
		s.stopped = true
		return true
	case errors.Is(err, machine.ErrTranscriptRejected):
		s.logf("batch %d dropped: %v", p.Seq, err)
		s.st.Pending = nil // its seq goes to the next batch
		s.save()
		return true
	}
	s.failures++
	if s.failures == 1 || s.failures%10 == 0 {
		s.logf("sending batch %d (attempt %d): %v", p.Seq, s.failures, err)
	}
	return false
}

// rewind goes back to the first batch collie is missing (acked + 1) and reads the transcript again from its start, with
// a fresh adapter: the batches after it are rebuilt and sent again.
func (s *Shipper) rewind(acked int64) {
	start, found := Position{}, false
	for _, st := range s.st.Starts {
		if st.Seq == acked+1 {
			start, found = st.Start, true
			break
		}
	}
	if !found {
		for _, st := range s.st.Starts {
			if st.Seq > acked {
				start = st.Start // the oldest one kept: what came before it cannot be resent
				break
			}
		}
		s.logf("collie is missing batches from %d on; resending from the oldest one kept", acked+1)
	} else {
		s.logf("collie is missing batches from %d on; resending them", acked+1)
	}
	starts := s.st.Starts[:0]
	for _, st := range s.st.Starts {
		if st.Seq <= acked {
			starts = append(starts, st)
		}
	}
	s.st.Starts, s.st.Acked, s.st.Pending, s.st.Pos = starts, acked, nil, start
	s.readPos, s.buf, s.bufBytes, s.adapter = start, nil, 0, s.NewAdapter()
	s.save()
}

func (s *Shipper) load() error {
	b, err := os.ReadFile(filepath.Join(s.Dir, StateFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st state
	if err := json.Unmarshal(b, &st); err != nil {
		return err
	}
	s.st = st
	return nil
}

// save writes the state atomically. It never holds the session token: the events in it are redacted.
func (s *Shipper) save() {
	b, err := json.Marshal(s.st)
	if err != nil {
		s.logf("saving its state: %v", err)
		return
	}
	path := filepath.Join(s.Dir, StateFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		s.logf("saving its state: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		s.logf("saving its state: %v", err)
	}
}
