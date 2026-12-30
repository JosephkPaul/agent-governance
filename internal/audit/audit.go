// Package audit keeps the tamper-evident record of every governance decision.
//
// Each event is stored as canonical JSON (RFC 8785) that names the hash of the
// event before it. The events are also the leaves of a Merkle tree (RFC 6962),
// and the tree head is signed at regular intervals. Changing, removing, or
// reordering any event therefore breaks a signed checkpoint. Events never hold
// prompts, answers, or tool arguments; they hold keyed digests of them.
package audit

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/mod/sumdb/tlog"

	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Decision values.
const (
	Allow         = "allow"
	Deny          = "deny"
	NeedsApproval = "needs_approval"
)

// Event is one thing that happened. Kind is a dotted name such as
// "agent.approve" or "tool.call"; Actor is "user:<email>", "agent:<id>", or
// "system"; Resource names what was acted on, such as "model:<id>".
type Event struct {
	Kind      string
	Actor     string
	AgentID   string
	SessionID string
	Resource  string
	Decision  string
	Detail    map[string]any
}

type record struct {
	Seq       int64          `json:"seq"`
	At        string         `json:"at"`
	Kind      string         `json:"kind"`
	Actor     string         `json:"actor"`
	AgentID   string         `json:"agent,omitzero"`
	SessionID string         `json:"session,omitzero"`
	Resource  string         `json:"resource,omitzero"`
	Decision  string         `json:"decision,omitzero"`
	Detail    map[string]any `json:"detail,omitzero"`
	Prev      string         `json:"prev"`
}

// Row is a stored event.
type Row struct {
	Seq       int64      `db:"seq" json:"seq"`
	At        store.Time `db:"at" json:"at"`
	Kind      string     `db:"kind" json:"kind"`
	Actor     string     `db:"actor" json:"actor"`
	AgentID   string     `db:"agent_id" json:"agent_id"`
	SessionID string     `db:"session_id" json:"session_id"`
	Resource  string     `db:"resource" json:"resource"`
	Decision  string     `db:"decision" json:"decision"`
	Record    string     `db:"record" json:"-"`
}

type hashRow struct {
	Index int64  `db:"idx"`
	Hash  string `db:"hash"`
}

// Write appends events inside the caller's transaction, so that a change and
// its audit record are stored together or not at all.
func Write(ctx context.Context, tx *store.Tx, events ...Event) error {
	if len(events) == 0 {
		return nil
	}
	// The update takes the row lock that puts concurrent writers in order. Every
	// writer waits for it, so there are only a few statements until the end of
	// the transaction. Write should be the last thing in it.
	var size int64
	if err := store.Scalar(ctx, tx, &size, `UPDATE audit_head SET size = size + ? WHERE id = 1 RETURNING size`, len(events)); err != nil {
		return fmt.Errorf("audit: lock head: %w", err)
	}
	first := size - int64(len(events))
	if first < 0 {
		return errors.New("audit: the head of the log is missing; restore a backup")
	}
	tree, err := loadFrontier(ctx, tx, first)
	if err != nil {
		return err
	}
	prev := ""
	if first > 0 {
		prev = tree[tlog.StoredHashIndex(0, first-1)].String()
	}
	now := store.Now()
	rows := make([]Row, 0, len(events))
	var hashes []hashRow
	for i, e := range events {
		seq := first + int64(i)
		body, err := encode(e, seq, now.Time, prev)
		if err != nil {
			return err
		}
		stored, err := tlog.StoredHashes(seq, body, tree)
		if err != nil {
			return fmt.Errorf("audit: hash event: %w", err)
		}
		for j, sum := range stored {
			idx := tlog.StoredHashIndex(0, seq) + int64(j)
			tree[idx] = sum
			hashes = append(hashes, hashRow{idx, sum.String()})
		}
		prev = stored[0].String()
		rows = append(rows, Row{
			Seq: seq, At: now, Kind: e.Kind, Actor: e.Actor, AgentID: e.AgentID, SessionID: e.SessionID,
			Resource: e.Resource, Decision: e.Decision, Record: string(body),
		})
	}
	if err := store.Insert(ctx, tx, "audit_events", rows...); err != nil {
		return err
	}
	return store.Insert(ctx, tx, "audit_hashes", hashes...)
}

func encode(e Event, seq int64, at time.Time, prev string) ([]byte, error) {
	body, err := json.Marshal(record{
		Seq: seq, At: at.Format("2006-01-02T15:04:05.000Z07:00"), Kind: e.Kind, Actor: e.Actor, AgentID: e.AgentID,
		SessionID: e.SessionID, Resource: e.Resource, Decision: e.Decision, Detail: e.Detail, Prev: prev,
	}, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return nil, fmt.Errorf("audit: encode event: %w", err)
	}
	v := jsontext.Value(body)
	if err := v.Canonicalize(); err != nil {
		return nil, fmt.Errorf("audit: canonical form: %w", err)
	}
	return v, nil
}

// hashMap serves tree hashes that were loaded ahead of time.
type hashMap map[int64]tlog.Hash

// ReadHashes implements tlog.HashReader.
func (m hashMap) ReadHashes(indexes []int64) ([]tlog.Hash, error) {
	out := make([]tlog.Hash, len(indexes))
	for i, idx := range indexes {
		h, ok := m[idx]
		if !ok {
			return nil, fmt.Errorf("audit: tree hash %d is missing", idx)
		}
		out[i] = h
	}
	return out, nil
}

// loadFrontier reads the roots of the complete subtrees that make up a tree of
// the given size. They are all that is needed to append to it or to compute
// its root: one hash per set bit of size. It also reads the last leaf, to which
// the next event refers.
func loadFrontier(ctx context.Context, q store.Queryer, size int64) (hashMap, error) {
	m := make(hashMap)
	if size == 0 {
		return m, nil
	}
	args := []any{tlog.StoredHashIndex(0, size-1)}
	for level := 1; size>>level > 0; level++ {
		if size>>level&1 == 1 {
			args = append(args, tlog.StoredHashIndex(level, size>>level-1))
		}
	}
	rows, err := store.Select[hashRow](ctx, q,
		`SELECT idx, hash FROM audit_hashes WHERE idx IN (?`+strings.Repeat(", ?", len(args)-1)+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("audit: read tree: %w", err)
	}
	for _, r := range rows {
		if m[r.Index], err = tlog.ParseHash(r.Hash); err != nil {
			return nil, fmt.Errorf("audit: tree hash %d: %w", r.Index, err)
		}
	}
	if len(m) != len(args) {
		return nil, errors.New("audit: the hash tree is incomplete; run \"agentgov audit verify\"")
	}
	return m, nil
}

// Filter narrows a listing. Zero fields match everything.
type Filter struct {
	Kind      string
	AgentID   string
	SessionID string
	Decision  string
	Before    int64 // only events with a lower sequence number
	Since     store.Time
	Limit     int // 100 if not set
}

// List returns matching events, newest first.
func List(ctx context.Context, q store.Queryer, f Filter) ([]Row, error) {
	where, args := []string{"1 = 1"}, []any{}
	add := func(cond string, arg any) { where, args = append(where, cond), append(args, arg) }
	if f.Kind != "" {
		add("kind LIKE ?", f.Kind+"%")
	}
	if f.AgentID != "" {
		add("agent_id = ?", f.AgentID)
	}
	if f.SessionID != "" {
		add("session_id = ?", f.SessionID)
	}
	if f.Decision != "" {
		add("decision = ?", f.Decision)
	}
	if f.Before > 0 {
		add("seq < ?", f.Before)
	}
	if !f.Since.IsZero() {
		add("at >= ?", f.Since)
	}
	args = append(args, cmp.Or(f.Limit, 100))
	return store.Select[Row](ctx, q, `SELECT `+store.Columns[Row]()+` FROM audit_events WHERE `+
		strings.Join(where, " AND ")+` ORDER BY seq DESC LIMIT ?`, args...)
}

// Export writes every event since a point in time to w, one JSON object per
// line and oldest first. A line is exactly the text that the event's leaf hash
// was computed from, so an auditor can check it without this program.
func Export(ctx context.Context, q store.Queryer, w io.Writer, since store.Time) error {
	const page = 1000
	for last := int64(-1); ; {
		rows, err := store.Select[struct {
			Seq    int64  `db:"seq"`
			Record string `db:"record"`
		}](ctx, q, `SELECT seq, record FROM audit_events WHERE seq > ? AND at >= ? ORDER BY seq LIMIT ?`, last, since, page)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := io.WriteString(w, r.Record+"\n"); err != nil {
				return err
			}
			last = r.Seq
		}
		if len(rows) < page {
			return nil
		}
	}
}

// Prune deletes events older than the cut-off. Their hashes stay, so the rest
// of the log and every checkpoint can still be verified.
func Prune(ctx context.Context, db *store.DB, before store.Time) (int64, error) {
	return db.Exec(ctx, `DELETE FROM audit_events WHERE at < ?`, before)
}

// matchColumns checks that the searchable columns of a row say the same as the
// signed record, and that the record follows the previous one.
func matchColumns(row Row, prev string) error {
	var rec record
	if err := json.Unmarshal([]byte(row.Record), &rec); err != nil {
		return fmt.Errorf("the record cannot be read: %w", err)
	}
	if rec.Seq != row.Seq || rec.Kind != row.Kind || rec.Actor != row.Actor || rec.AgentID != row.AgentID ||
		rec.SessionID != row.SessionID || rec.Resource != row.Resource || rec.Decision != row.Decision {
		return errors.New("the indexed columns differ from the signed record")
	}
	if prev != "" && rec.Prev != prev {
		return errors.New("the record does not follow the event before it")
	}
	return nil
}
