package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// A session's outbox is a directory of its own (Shipper.Dir), outside the session's dir so it outlives the session:
//   - LogFile holds every batch cut from the transcript, one JSON line each ({seq, end, events}, already redacted),
//     written before the batch is sent. Lifecycle events are in it like any other event, so a batch is always sent
//     again exactly as it was first cut;
//   - StateFile holds the transcript's path, how far it was read, the last seq collie acked and whether the session
//     is closed (finished: nothing more will be added).
//
// Neither ever holds a token.
const (
	StateFile = "state.json"
	LogFile   = "batches.jsonl"
)

// Batch limits of POST /machine/v1/sessions/:id/transcript: at most 500 events and 256 KB per request. MaxBytes keeps
// room under the limit for the request's envelope.
const (
	MaxEvents = 500
	MaxBytes  = 250 * 1024
)

const (
	// keepAcked is how many acked batches stay in the log, to send again when collie says it is missing them (409).
	keepAcked = 64
	// maxUnacked is how much of the log may wait unacked before the transcript is no longer read (it is read again
	// once collie catches up).
	maxUnacked = 64 << 20
)

// Poster is the transcript endpoint of collie's machine API (machine.Client.PostTranscript).
type Poster interface {
	PostTranscript(ctx context.Context, sessionID, seq int64, events any) (int64, error)
}

// Position is a point in the transcript file: the byte offset of a line and how many of that line's events come
// before it (Skip 0 is the line's start).
type Position struct {
	Offset int64 `json:"offset"`
	Skip   int   `json:"skip,omitempty"`
}

func (p Position) after(q Position) bool {
	return p.Offset > q.Offset || (p.Offset == q.Offset && p.Skip > q.Skip)
}

type state struct {
	// Path is the transcript file, once found.
	Path string `json:"path,omitempty"`
	// Pos is where the events not cut into a batch yet start.
	Pos   Position `json:"pos"`
	Acked int64    `json:"acked_seq"`
	// Gone means collie takes no more of this session's transcript (410).
	Gone bool `json:"gone,omitempty"`
	// Closed means the session finished: the log holds all there is to send.
	Closed bool `json:"closed,omitempty"`
}

// logLine is one batch in the log.
type logLine struct {
	Seq    int64           `json:"seq"`
	End    Position        `json:"end"`
	Events json.RawMessage `json:"events"`
}

// entry is where a batch is in the log.
type entry struct {
	seq    int64
	end    Position
	offset int64
	size   int64 // the line's size, newline included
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
// events (Adapter), redacts them (Redactor), cuts them into batches of at most MaxEvents events and MaxBytes, at least
// every FlushEvery while events arrive, writes each batch to the session's outbox (LogFile) and posts the batches in
// order, one at a time. Whatever happens to poimo-agent or collie, a batch is sent with the seq it was cut with and
// the same events, so collie stores every event once. Failing to ship never touches the agent: errors are logged and
// retried with backoff.
type Shipper struct {
	SessionID int64
	// Dir is the session's outbox (created when needed).
	Dir string
	// Locate returns the transcript file's path, or "" while it does not exist yet. Called until it finds one.
	Locate func() string
	// From is where reading starts in the transcript file once Locate finds it, for an outbox that shipped nothing of
	// it yet: the file's size when the agent resumed a session whose earlier runs another collie session shipped.
	// Relocate calls Locate on every read, and moves to the start of the file it names when that changes (an agent
	// session started fresh after a resume of another one failed).
	From       int64
	Relocate   bool
	NewAdapter func() Adapter
	Redactor   *Redactor
	API        Poster
	Logf       func(format string, args ...any)
	// Poll is how often the file is read (default 500ms), FlushEvery the longest an event waits for its batch (default
	// 2s), RetryMin and RetryMax the backoff between failed posts (default 1s to 30s).
	Poll, FlushEvery, RetryMin, RetryMax time.Duration

	st       state
	entries  []entry // the batches in the log, in order
	nextSeq  int64
	logFile  *os.File
	adapter  Adapter
	readPos  Position
	buf      []buffered
	bufBytes int
	oldest   time.Time // when the oldest buffered event was buffered
	stopped  bool
	failures int
	backoff  time.Duration
	nextTry  time.Time

	ctx    context.Context
	cancel context.CancelFunc
	// sendCtx bounds the posts made before Close: Close cancels it, so a post stuck on a slow collie does not hold the
	// close back (the batch is sent again within the close's deadline).
	sendCtx    context.Context
	sendCancel context.CancelFunc
	closeCh    chan closeReq
	done       chan struct{}
	pending    bool // after Close: batches were left unsent
}

// Start loads what a previous run left in the outbox, adds a lifecycle event in state (started, or resumed: after what
// the agent wrote before poimo-agent stopped) and follows the transcript in the background.
func (s *Shipper) Start(state string) {
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.sendCtx, s.sendCancel = context.WithCancel(s.ctx)
	s.closeCh = make(chan closeReq, 1) // run takes it before its next post, even while it is sending a backlog
	s.done = make(chan struct{})
	if !s.begin(state) {
		s.cancel()
		s.closeLog()
		close(s.done)
		return
	}
	go s.run()
}

// Done is closed once the shipper stopped following the transcript: after Close, or on its own when collie takes no
// more of it (410) or there was nothing to ship. Nil before Start.
func (s *Shipper) Done() <-chan struct{} { return s.done }

// Close adds a lifecycle event in state (finished, suspended), writes everything left to the outbox and ships it,
// giving up after timeout. It reports whether batches were left unsent: they stay in the outbox, for Drain (a finished
// session) or the next run (a suspended one).
func (s *Shipper) Close(state string, timeout time.Duration) bool {
	if s == nil || s.done == nil {
		return false
	}
	select {
	case s.closeCh <- closeReq{state: state, deadline: time.Now().Add(timeout)}:
		s.sendCancel() // a post in flight gives way to the close
	case <-s.done:
		// It stopped on its own (collie said gone): nothing more to send.
		if state == Finished && s.st.Gone {
			s.st.Closed = true
			s.finish()
		}
		return s.pending
	}
	select {
	case <-s.done:
	case <-time.After(timeout + time.Second):
		s.cancel()
		<-s.done
	}
	return s.pending
}

// Drain sends what an outbox still holds, without reading any transcript: the outbox of a session that finished while
// collie could not be reached, or one a previous run of poimo-agent left. It retries with backoff until everything is
// acked or collie says the session is gone (the outbox is then removed), or ctx ends (it stays for the next run).
func (s *Shipper) Drain(ctx context.Context) {
	s.ctx, s.cancel = context.WithCancel(ctx)
	defer s.cancel()
	defer s.closeLog()
	if err := s.load(); err != nil {
		s.logf("its outbox cannot be read: %v", err)
		return
	}
	s.st.Closed = true
	s.save()
	for !s.st.Gone && !s.stopped && s.unsent() != nil {
		if s.trySend(nil) {
			continue
		}
		t := time.NewTimer(time.Until(s.nextTry))
		select {
		case <-s.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
	s.finish()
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

// begin is the start of Start. It reports false when there is nothing to ship.
func (s *Shipper) begin(lifecycle string) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			s.logf("not shipping: %v", r)
			ok = false
		}
	}()
	if err := s.load(); err != nil {
		s.logf("its outbox cannot be read: %v", err)
		return false
	}
	if s.st.Gone {
		return false
	}
	s.st.Closed = false
	s.adapter = s.NewAdapter()
	s.readPos = s.st.Pos
	s.warm()
	if lifecycle != Started {
		for s.read() {
		}
	}
	s.push(LifecycleEvent(lifecycle, ""))
	s.cut(true) // a lifecycle event goes to the outbox at once
	return true
}

// warm brings a fresh adapter to the state it had at the saved position by parsing the lines before it again (their
// events were cut already, and their credentials are learned again): an adapter that keeps state between lines (Claude's usage per message) then gives the same
// events it would have given without the restart, and a saved Skip counts the same events.
func (s *Shipper) warm() {
	if s.readPos.Offset == 0 || s.st.Path == "" {
		return
	}
	f, err := os.Open(s.st.Path)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReaderSize(io.LimitReader(f, s.readPos.Offset), 64*1024)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		// The credentials those events carried (a lease token claim_task returned) stay redacted in what follows.
		for _, e := range s.adapter.Parse(bytes.TrimRight(line, "\r\n")) {
			s.Redactor.Learn(e)
		}
	}
}

func (s *Shipper) run() {
	defer close(s.done)
	defer s.cancel()
	defer s.closeLog()
	defer func() {
		if r := recover(); r != nil {
			s.logf("stopped shipping: %v", r)
			s.pending = true
		}
	}()
	var closing *closeReq
	for {
		if s.st.Gone || s.stopped {
			s.finish()
			return
		}
		if closing != nil && !time.Now().Before(closing.deadline) {
			s.pending = s.unsent() != nil
			s.finish()
			return
		}
		if closing == nil {
			select {
			case req := <-s.closeCh:
				closing = s.beginClose(req)
				continue
			default:
			}
			s.read()
			s.cut(false)
		}
		switch {
		case s.unsent() != nil && !time.Now().Before(s.nextTry):
			if s.trySend(closing) {
				continue
			}
		case s.unsent() == nil && closing != nil:
			s.finish()
			return // everything is shipped
		}
		wait := dur(s.Poll, 500*time.Millisecond)
		if until := time.Until(s.nextTry); s.unsent() != nil && until < wait {
			wait = max(until, time.Millisecond)
		}
		if closing != nil {
			wait = max(min(wait, time.Until(closing.deadline)), time.Millisecond)
		}
		t := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			t.Stop()
			s.pending = s.unsent() != nil
			return
		case req := <-s.closeCh:
			t.Stop()
			closing = s.beginClose(req)
		case <-t.C:
		}
	}
}

// beginClose writes everything the agent wrote, then the lifecycle event, to the outbox, so it is all persisted
// whatever collie does within the close's deadline.
func (s *Shipper) beginClose(req closeReq) *closeReq {
	for s.read() {
		s.cut(false) // a full buffer stops read: cut it so the rest is read too
	}
	s.push(LifecycleEvent(req.state, ""))
	s.cut(true)
	if req.state == Finished {
		s.st.Closed = true
		s.save()
	}
	s.nextTry = time.Time{}
	return &req
}

// trySend sends the oldest unsent batch, within the close deadline while closing. It reports false when that failed;
// the next try waits until nextTry.
func (s *Shipper) trySend(closing *closeReq) bool {
	ctx := s.ctx
	if s.sendCtx != nil {
		ctx = s.sendCtx
	}
	if closing != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(s.ctx, closing.deadline)
		defer cancel()
	}
	if s.send(ctx) {
		s.backoff, s.nextTry = 0, time.Time{}
		return true
	}
	s.backoff = min(max(dur(s.RetryMin, time.Second), s.backoff*2), dur(s.RetryMax, 30*time.Second))
	if closing != nil {
		s.backoff = min(s.backoff, 500*time.Millisecond)
	}
	s.nextTry = time.Now().Add(s.backoff)
	return false
}

// finish removes the outbox of a closed session that has nothing left to send, or that collie no longer takes. A
// session that goes on keeps it: its state says how far it got (and that collie no longer takes it).
func (s *Shipper) finish() {
	if s.st.Closed && (s.st.Gone || s.unsent() == nil) {
		s.closeLog()
		if err := os.RemoveAll(s.Dir); err != nil {
			s.logf("removing its outbox: %v", err)
		}
	}
}

// unsent is the oldest batch collie has not acked, or nil.
func (s *Shipper) unsent() *entry {
	for i := range s.entries {
		if s.entries[i].seq > s.st.Acked {
			return &s.entries[i]
		}
	}
	return nil
}

func (s *Shipper) unackedBytes() int64 {
	var n int64
	for _, e := range s.entries {
		if e.seq > s.st.Acked {
			n += e.size
		}
	}
	return n
}

// read reads the complete lines added to the transcript since the last read, as events into the buffer. It reports
// whether it read anything. A partial last line is left for the next read.
func (s *Shipper) read() bool {
	if s.unackedBytes() > maxUnacked || len(s.buf) >= 4*MaxEvents {
		return false // collie is behind: the transcript waits on disk
	}
	if s.st.Path == "" {
		if s.Locate == nil {
			return false
		}
		if s.st.Path = s.Locate(); s.st.Path == "" {
			return false
		}
		if s.From > 0 && s.readPos == (Position{}) {
			// The earlier runs were shipped already: only what is added from here on is this session's. Their
			// credentials are learned all the same (warm), so this session never ships one of them in plain text.
			s.readPos = Position{Offset: s.From}
			s.st.Pos = s.readPos
			s.warm()
		}
	} else if s.Relocate && s.Locate != nil {
		if p := s.Locate(); p != "" && p != s.st.Path && !s.moveTo(p) {
			return false
		}
	}
	return s.readFile()
}

// moveTo switches to a new transcript file (Relocate) once what the current one holds is in the outbox: its unread
// lines are read and every buffered event is cut first, so the outbox's position never mixes the two files. It
// reports false, and stays on the current file, while that cannot be done yet (collie is behind, the outbox cannot be
// written).
func (s *Shipper) moveTo(p string) bool {
	for {
		more := s.readFile()
		s.cut(true)
		if len(s.buf) > 0 {
			return false
		}
		if !more {
			break
		}
	}
	if s.unackedBytes() > maxUnacked {
		return false // reading stopped before the end of the file
	}
	s.st.Path, s.readPos, s.st.Pos = p, Position{}, Position{}
	s.adapter = s.NewAdapter()
	s.save()
	return true
}

// readFile reads the complete lines added to the current transcript file since the last read (see read).
func (s *Shipper) readFile() bool {
	if s.unackedBytes() > maxUnacked || len(s.buf) >= 4*MaxEvents {
		return false
	}
	f, err := os.Open(s.st.Path)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() <= s.readPos.Offset {
		return false
	}
	if _, err := f.Seek(s.readPos.Offset, io.SeekStart); err != nil {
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
		// Learn the credentials of every event of the line first, the ones a saved Skip passes over included (shipped
		// before a restart): a later event of the line that repeats one in plain text is redacted too.
		for _, e := range events {
			s.Redactor.Learn(e)
		}
		for i := s.readPos.Skip; i < len(events); i++ {
			s.readPos = Position{Offset: start, Skip: i + 1}
			if i == len(events)-1 {
				s.readPos = Position{Offset: end}
			}
			s.push(s.Redactor.Prepare(events[i]))
		}
		s.readPos = Position{Offset: end}
		if len(s.buf) == 0 {
			s.st.Pos = s.readPos // nothing waits: these lines need not be read again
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

// cut moves the buffer into batches in the outbox while it is full, its oldest event has waited FlushEvery, or force.
func (s *Shipper) cut(force bool) {
	for len(s.buf) > 0 {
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
		end := s.buf[n-1].after
		if n == len(s.buf) {
			end = s.readPos // past the lines with no events after the last one too
		}
		events := make([]Event, n)
		for i := range events {
			events[i] = s.buf[i].event
		}
		if err := s.appendLog(s.nextSeq, end, events); err != nil {
			s.logf("writing batch %d to its outbox: %v", s.nextSeq, err)
			return // the events stay buffered; the next cut tries again
		}
		s.nextSeq++
		s.buf = s.buf[n:]
		s.bufBytes -= size
		if len(s.buf) == 0 {
			s.buf, s.bufBytes = nil, 0
		}
		s.st.Pos = end
		s.save()
	}
}

// send posts the oldest unsent batch, exactly as it is in the log. It reports false when it should be retried later.
func (s *Shipper) send(ctx context.Context) bool {
	e := *s.unsent()
	line, err := s.readLog(e)
	if err != nil {
		s.logf("reading batch %d from its outbox: %v", e.seq, err)
		return false
	}
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	acked, err := s.API.PostTranscript(c, s.SessionID, e.seq, line.Events)
	cancel()
	var gap *machine.TranscriptGap
	switch {
	case err == nil && acked >= e.seq:
		if acked > e.seq {
			s.logf("collie already holds batches up to %d (sent %d)", acked, e.seq)
		}
		s.st.Acked, s.failures = acked, 0
		s.save()
		s.compact()
		return true
	case err == nil:
		err = fmt.Errorf("collie acked %d for batch %d", acked, e.seq)
	case errors.As(err, &gap):
		s.resendFrom(gap.Acked)
		return true
	case errors.Is(err, machine.ErrGone):
		s.logf("collie takes no more of this session's transcript: %v", err)
		s.st.Gone = true
		s.save()
		return true
	case errors.Is(err, machine.ErrRevoked):
		s.stopped = true
		return true
	case errors.Is(err, machine.ErrTranscriptRejected):
		// Events are bounded (Prepare) and batches cut under the limits, so collie cannot take this batch at all.
		s.logf("batch %d dropped: %v", e.seq, err)
		s.renumber(e.seq, e.seq)
		return true
	}
	s.failures++
	if s.failures == 1 || s.failures%10 == 0 {
		s.logf("sending batch %d (attempt %d): %v", e.seq, s.failures, err)
	}
	return false
}

// resendFrom handles collie's 409: it holds the batches up to acked only. The ones after it are sent again from the
// log, as they were cut, lifecycle events included. When the log no longer has acked + 1 (collie lost more than
// keepAcked batches), the batches it has are renumbered from acked + 1.
func (s *Shipper) resendFrom(acked int64) {
	s.st.Acked = acked
	if len(s.entries) > 0 && s.entries[0].seq > acked+1 {
		s.logf("collie is missing batches %d to %d, which are no longer kept; sending the ones kept from %d on", acked+1, s.entries[0].seq-1, acked+1)
		s.renumber(s.entries[0].seq, -1)
		return
	}
	s.logf("collie is missing batches from %d on; sending them again", acked+1)
	s.nextSeq = max(s.nextSeq, acked+1)
	s.save()
}

// renumber rewrites the log without batch drop (-1: none) and with the batches from `from` on numbered from
// Acked + 1.
func (s *Shipper) renumber(from, drop int64) {
	seq := s.st.Acked + 1
	var lines []logLine
	for _, e := range s.entries {
		if e.seq == drop {
			continue
		}
		l, err := s.readLog(e)
		if err != nil {
			s.logf("reading batch %d from its outbox: %v", e.seq, err)
			continue
		}
		if e.seq >= from {
			l.Seq = seq
			seq++
		}
		lines = append(lines, l)
	}
	if err := s.rewriteLog(lines); err != nil {
		s.logf("rewriting its outbox: %v", err)
		return
	}
	s.nextSeq = s.st.Acked + 1
	if n := len(s.entries); n > 0 {
		s.nextSeq = max(s.nextSeq, s.entries[n-1].seq+1)
	}
	s.save()
}

// compact drops acked batches from the log once there are many, keeping the last keepAcked.
func (s *Shipper) compact() {
	acked := 0
	for _, e := range s.entries {
		if e.seq <= s.st.Acked {
			acked++
		}
	}
	if acked <= 4*keepAcked {
		return
	}
	var lines []logLine
	for _, e := range s.entries {
		if e.seq <= s.st.Acked-keepAcked {
			continue
		}
		l, err := s.readLog(e)
		if err != nil {
			s.logf("compacting its outbox: %v", err)
			return
		}
		lines = append(lines, l)
	}
	if err := s.rewriteLog(lines); err != nil {
		s.logf("compacting its outbox: %v", err)
	}
}

// load reads the outbox: the state and the batches in the log. A partial last line (a crash while it was written) is
// cut off. The position and the next seq follow the log, so a batch written just before a crash, before the state
// was saved, is not cut again.
func (s *Shipper) load() error {
	s.nextSeq = 1
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, StateFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &s.st); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, LogFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	s.logFile = f
	s.entries = nil
	r := bufio.NewReader(f)
	var off int64
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break
		}
		var l logLine
		if json.Unmarshal(line, &l) != nil {
			break
		}
		s.entries = append(s.entries, entry{seq: l.Seq, end: l.End, offset: off, size: int64(len(line))})
		off += int64(len(line))
	}
	if err := f.Truncate(off); err != nil {
		return err
	}
	s.nextSeq = s.st.Acked + 1
	if n := len(s.entries); n > 0 {
		last := s.entries[n-1]
		s.nextSeq = max(s.nextSeq, last.seq+1)
		if last.end.after(s.st.Pos) {
			s.st.Pos = last.end
		}
	}
	return nil
}

func (s *Shipper) appendLog(seq int64, end Position, events []Event) error {
	if s.logFile == nil {
		return errors.New("the outbox is not open")
	}
	evs, err := json.Marshal(events)
	if err != nil {
		return err
	}
	b, err := json.Marshal(logLine{Seq: seq, End: end, Events: evs})
	if err != nil {
		return err
	}
	b = append(b, '\n')
	off, err := s.logFile.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := s.logFile.Write(b); err != nil {
		_ = s.logFile.Truncate(off)
		return err
	}
	if err := s.logFile.Sync(); err != nil {
		return err
	}
	s.entries = append(s.entries, entry{seq: seq, end: end, offset: off, size: int64(len(b))})
	return nil
}

func (s *Shipper) readLog(e entry) (logLine, error) {
	var l logLine
	if s.logFile == nil {
		return l, errors.New("the outbox is not open")
	}
	b := make([]byte, e.size)
	if _, err := s.logFile.ReadAt(b, e.offset); err != nil {
		return l, err
	}
	err := json.Unmarshal(b, &l)
	return l, err
}

// rewriteLog replaces the log with lines, atomically.
func (s *Shipper) rewriteLog(lines []logLine) error {
	path := filepath.Join(s.Dir, LogFile)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	var entries []entry
	var off int64
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err == nil {
			b = append(b, '\n')
			_, err = f.Write(b)
		}
		if err != nil {
			f.Close()
			return err
		}
		entries = append(entries, entry{seq: l.Seq, end: l.End, offset: off, size: int64(len(b))})
		off += int64(len(b))
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		f.Close()
		return err
	}
	s.closeLog()
	s.logFile, s.entries = f, entries
	return nil
}

func (s *Shipper) closeLog() {
	if s.logFile != nil {
		_ = s.logFile.Close()
		s.logFile = nil
	}
}

// save writes the state atomically.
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
