package audit

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/store"
)

// ErrClosed is returned when an event arrives after Close.
var ErrClosed = errors.New("audit: log is closed")

// maxBatch bounds how many events one transaction stores.
const maxBatch = 256

// Log appends events from many goroutines. Events that arrive while a
// transaction is being written share the next one, so the cost of a durable
// write is spread over all of them.
type Log struct {
	db     *store.DB
	log    *slog.Logger
	queue  chan pending
	done   chan struct{}
	closed chan struct{}
	once   sync.Once
}

type pending struct {
	events []Event
	result chan error
}

// Start runs the writer until Close is called.
func Start(db *store.DB, log *slog.Logger) *Log {
	l := &Log{
		db: db, log: log,
		queue: make(chan pending, maxBatch), done: make(chan struct{}), closed: make(chan struct{}),
	}
	go l.run()
	return l
}

// Append stores events and returns once they are durable. Callers that are
// about to let an agent change something must not continue when it fails.
func (l *Log) Append(ctx context.Context, events ...Event) error {
	p := pending{events, make(chan error, 1)}
	select {
	case <-l.closed:
		return ErrClosed
	case l.queue <- p:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-p.result:
		return err
	case <-l.done:
		// The writer has stopped; it may have handled this event first.
		select {
		case err := <-p.result:
			return err
		default:
			return ErrClosed
		}
	}
}

// Close writes the events that are still queued and stops the writer.
func (l *Log) Close() {
	l.once.Do(func() { close(l.closed) })
	<-l.done
}

func (l *Log) run() {
	defer close(l.done)
	for {
		select {
		case p := <-l.queue:
			l.flush(p)
		case <-l.closed:
			for {
				select {
				case p := <-l.queue:
					l.flush(p)
				default:
					return
				}
			}
		}
	}
}

func (l *Log) flush(first pending) {
	batch, events := []pending{first}, first.events
	for len(events) < maxBatch {
		select {
		case p := <-l.queue:
			batch, events = append(batch, p), append(events, p.events...)
			continue
		default:
		}
		break
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := l.db.Tx(ctx, func(tx *store.Tx) error { return Write(ctx, tx, events...) })
	if err != nil {
		l.log.Error("audit events could not be stored", "events", len(events), "error", err)
	}
	for _, p := range batch {
		p.result <- err
	}
}
