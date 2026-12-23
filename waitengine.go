package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// wait-code is built around one rule: the deadline and the record of what has
// been searched belong to the engine, not to the code doing the searching.
//
// Sources (IMAP accounts, or the local store) run on their own and report each
// folder and each code as they go. Nothing they have reported can be lost to a
// later error, and the engine answers when the deadline comes whether or not a
// source is still stuck in a connect, a logout or a disk read.

const (
	// waitSettle is how long a found code waits for searches still in flight,
	// so that the newest of several codes wins.
	waitSettle = time.Second
	// waitWorkerGrace is how long sources get, after the deadline, to report
	// what they had already fetched. Messages are reported as they are read,
	// so this only has to cover one still being parsed.
	waitWorkerGrace = 200 * time.Millisecond
)

// waitSource is one thing that must be searched before tb may say there is no
// code. round makes a single pass over it.
type waitSource struct {
	name  string
	round func(ctx context.Context, r *waitReporter)
}

type waitSourceState struct {
	name   string
	busy   bool
	rounds int
	// err says why the source as a whole could not be searched on its latest
	// try.
	err      error
	listed   bool // folders is known
	folders  []string
	searched map[string]bool  // searched at least once
	failed   map[string]error // latest try failed
}

type waitLedger struct {
	ctx     context.Context
	opts    waitCodeOptions
	changed chan struct{}

	mu       sync.Mutex
	sources  []*waitSourceState // nil until setup has finished
	found    bool
	code     string
	codeWhen time.Time
	fatal    error
}

func (l *waitLedger) poke() {
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

func (l *waitLedger) update(f func()) {
	l.mu.Lock()
	f()
	l.mu.Unlock()
	l.poke()
}

// waitReporter is how a source tells the ledger what it did.
type waitReporter struct {
	l *waitLedger
	s *waitSourceState
}

// folders records which folders exist in the source and have to be searched.
func (r *waitReporter) folders(names []string) {
	r.l.update(func() {
		r.s.listed, r.s.folders, r.s.err = true, names, nil
	})
}

// found takes every message as soon as it has been read.
func (r *waitReporter) found(m MailSummary) {
	code, ok := findMatchingCode([]MailSummary{m}, r.l.opts)
	if !ok {
		return
	}
	r.l.update(func() {
		if !r.l.found || m.When.After(r.l.codeWhen) {
			r.l.found, r.l.code, r.l.codeWhen = true, code, m.When
		}
	})
}

func (r *waitReporter) searched(folder string) {
	r.l.update(func() {
		r.s.searched[folder] = true
		delete(r.s.failed, folder)
	})
}

// expired reports that the wait is over. A dial or socket deadline can fire a
// moment before the context itself says so, hence the look at the clock.
func (l *waitLedger) expired() bool {
	deadline, ok := l.ctx.Deadline()
	return l.ctx.Err() != nil || (ok && !time.Now().Before(deadline))
}

// folderFailed and sourceFailed ignore errors that arrive after the deadline:
// those come from tb cutting its own connections. What was never searched is
// already on record as such.
func (r *waitReporter) folderFailed(folder string, err error) {
	if r.l.expired() {
		return
	}
	r.l.update(func() { r.s.failed[folder] = err })
}

func (r *waitReporter) sourceFailed(err error) {
	if r.l.expired() {
		return
	}
	r.l.update(func() { r.s.err = err })
}

// fatal ends the wait at once: waiting longer cannot help.
func (r *waitReporter) fatal(err error) { r.l.setFatal(err) }

func (l *waitLedger) setFatal(err error) {
	if !errors.Is(err, errWaitStale) && !errors.Is(err, errWaitSearchFailed) {
		err = fmt.Errorf("%w: %v", errWaitSearchFailed, err)
	}
	l.update(func() {
		if l.fatal == nil {
			l.fatal = err
		}
	})
}

// status reports whether the wait can end now, whether a code is in hand, and
// whether any search is still in flight.
func (l *waitLedger) status() (over, found, idle bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	idle = l.sources != nil
	nothingToSearch := l.sources != nil
	for _, s := range l.sources {
		if s.busy || s.rounds == 0 {
			idle = false
		}
		if !s.listed || s.err != nil || len(s.folders) > 0 {
			nothingToSearch = false
		}
	}
	if nothingToSearch && l.fatal == nil {
		l.fatal = fmt.Errorf("%w: no folder named %q in any account in scope", errWaitSearchFailed, l.opts.Folder)
	}
	return l.fatal != nil, l.found, idle
}

// unsearched names everything that stands between tb and saying "no code".
func (l *waitLedger) unsearched() []string {
	var out []string
	for _, s := range l.sources {
		if s.err != nil {
			out = append(out, fmt.Sprintf("%s: %v", s.name, s.err))
		}
		if !s.listed {
			if s.err == nil {
				out = append(out, s.name+": not reached before the timeout")
			}
			continue
		}
		for _, folder := range s.folders {
			switch {
			case s.failed[folder] != nil:
				out = append(out, fmt.Sprintf("%s folder %s: %v", s.name, folder, s.failed[folder]))
			case !s.searched[folder] && s.err == nil:
				out = append(out, fmt.Sprintf("%s folder %s: not reached before the timeout", s.name, folder))
			}
		}
	}
	return out
}

// verdict is the answer once the wait is over. A code in hand always wins.
func (l *waitLedger) verdict() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.found:
		return l.code, nil
	case l.fatal != nil:
		return "", l.fatal
	case l.sources == nil:
		return "", fmt.Errorf("%w: nothing was searched; the profile was still being read at the timeout", errWaitSearchFailed)
	}
	if missing := l.unsearched(); len(missing) > 0 {
		return "", fmt.Errorf("%w: not searched: %s", errWaitSearchFailed, strings.Join(missing, "; "))
	}
	if !l.opts.Since.IsZero() {
		return "", fmt.Errorf("%w (since %s)", errWaitTimeout, l.opts.Since.Format(time.RFC3339))
	}
	return "", errWaitTimeout
}

// waitForCode searches every source again and again until a message yields a
// code or opts.Timeout passes. setup names the sources; it runs under the same
// deadline as the searching.
func waitForCode(ctx context.Context, opts waitCodeOptions, setup func(context.Context) ([]waitSource, error)) (string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	l := &waitLedger{ctx: ctx, opts: opts, changed: make(chan struct{}, 1)}

	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		sources, err := setup(ctx)
		if err == nil && len(sources) == 0 {
			err = errors.New("nothing to search")
		}
		if err != nil {
			l.setFatal(err)
			return
		}
		states := make([]*waitSourceState, len(sources))
		for i, src := range sources {
			states[i] = &waitSourceState{name: src.name, searched: map[string]bool{}, failed: map[string]error{}}
		}
		l.update(func() { l.sources = states })
		for i := range sources {
			workers.Add(1)
			go func(src waitSource, s *waitSourceState) {
				defer workers.Done()
				for ctx.Err() == nil {
					l.update(func() { s.busy = true })
					src.round(ctx, &waitReporter{l: l, s: s})
					l.update(func() { s.busy = false; s.rounds++ })
					select {
					case <-ctx.Done():
					case <-time.After(interval):
					}
				}
			}(sources[i], states[i])
		}
	}()

	var settle <-chan time.Time
wait:
	for {
		select {
		case <-ctx.Done():
			break wait
		case <-settle:
			break wait
		case <-l.changed:
			over, found, idle := l.status()
			if over || (found && idle) {
				break wait
			}
			if found && settle == nil {
				settle = time.After(waitSettle)
			}
		}
	}
	cancel()

	stopped := make(chan struct{})
	go func() {
		workers.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(waitWorkerGrace):
		// Something ignored the deadline. The command ends regardless.
	}
	return l.verdict()
}
