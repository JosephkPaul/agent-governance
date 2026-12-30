package audit

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/mod/sumdb/note"
	"golang.org/x/mod/sumdb/tlog"

	"github.com/JosephkPaul/agent-governance/internal/store"
)

// origin names this log in signed checkpoints (C2SP tlog-checkpoint format).
const origin = "agentgov/audit"

type checkpointRow struct {
	Size      int64      `db:"size"`
	Root      string     `db:"root"`
	Note      string     `db:"note"`
	CreatedAt store.Time `db:"created_at"`
}

// Signer signs checkpoints with an Ed25519 key.
type Signer struct {
	key      ed25519.PrivateKey
	verifier note.Verifier
	// VerifierKey is the public key in the format that note tools accept.
	VerifierKey string
}

// NewSigner prepares a checkpoint signer.
func NewSigner(key ed25519.PrivateKey) (*Signer, error) {
	vkey, err := note.NewEd25519VerifierKey(origin, key.Public().(ed25519.PublicKey))
	if err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	v, err := note.NewVerifier(vkey)
	if err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	return &Signer{key: key, verifier: v, VerifierKey: vkey}, nil
}

// Name implements note.Signer.
func (s *Signer) Name() string { return s.verifier.Name() }

// KeyHash implements note.Signer.
func (s *Signer) KeyHash() uint32 { return s.verifier.KeyHash() }

// Sign implements note.Signer.
func (s *Signer) Sign(msg []byte) ([]byte, error) { return ed25519.Sign(s.key, msg), nil }

// Checkpoint signs the current tree head if events were added since the last
// checkpoint. When anchor names a file, the signed note is also appended
// there: a copy outside the database exposes a rewrite even by someone who
// holds both the database and the signing key.
func (s *Signer) Checkpoint(ctx context.Context, db *store.DB, anchor string) error {
	var signed []byte
	err := db.Tx(ctx, func(tx *store.Tx) error {
		h, err := store.Get[head](ctx, tx, `SELECT size, prev FROM audit_head WHERE id = 1`)
		if err != nil {
			return err
		}
		var last int64
		if err := store.Scalar(ctx, tx, &last, `SELECT COALESCE(MAX(size), 0) FROM audit_checkpoints`); err != nil || h.Size == last {
			return err
		}
		tree, err := loadFrontier(ctx, tx, h.Size)
		if err != nil {
			return err
		}
		root, err := tlog.TreeHash(h.Size, tree)
		if err != nil {
			return err
		}
		if signed, err = note.Sign(&note.Note{Text: formatTree(h.Size, root)}, s); err != nil {
			return err
		}
		return store.Insert(ctx, tx, "audit_checkpoints", checkpointRow{h.Size, root.String(), string(signed), store.Now()})
	})
	if err != nil || signed == nil || anchor == "" {
		return err
	}
	f, err := os.OpenFile(anchor, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("audit: open checkpoint file: %w", err)
	}
	_, werr := f.Write(append(signed, '\n'))
	return errors.Join(werr, f.Close())
}

func formatTree(size int64, root tlog.Hash) string {
	return origin + "\n" + strconv.FormatInt(size, 10) + "\n" + base64.StdEncoding.EncodeToString(root[:]) + "\n"
}

func parseTree(text string) (int64, tlog.Hash, error) {
	lines := strings.Split(text, "\n")
	if len(lines) < 4 || lines[0] != origin {
		return 0, tlog.Hash{}, errors.New("not a checkpoint of this log")
	}
	size, err := strconv.ParseInt(lines[1], 10, 64)
	if err != nil {
		return 0, tlog.Hash{}, err
	}
	root, err := tlog.ParseHash(lines[2])
	return size, root, err
}

// Report is the result of a verification.
type Report struct {
	Events      int64    `json:"events"`      // events the log has recorded
	Checked     int64    `json:"checked"`     // events still stored and checked
	Checkpoints int64    `json:"checkpoints"` // signed checkpoints checked
	Problems    []string `json:"problems"`
}

// OK reports whether the log is intact.
func (r Report) OK() bool { return len(r.Problems) == 0 }

const maxProblems = 20

func (r *Report) problem(format string, args ...any) {
	if len(r.Problems) < maxProblems {
		r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
	}
}

// Verify recomputes the whole tree from the stored leaf hashes, compares it
// with every signed checkpoint, and compares every stored event with its leaf.
// Anchored holds signed notes kept outside the database, if any.
func Verify(ctx context.Context, db *store.DB, vkey string, anchored []string) (Report, error) {
	r := Report{Problems: []string{}}
	verifier, err := note.NewVerifier(vkey)
	if err != nil {
		return r, err
	}
	h, err := store.Get[head](ctx, db, `SELECT size, prev FROM audit_head WHERE id = 1`)
	if err != nil {
		return r, err
	}
	r.Events = h.Size
	tree, err := rebuild(ctx, db, h.Size, &r)
	if err != nil {
		return r, err
	}
	if err := verifyEvents(ctx, db, h, tree, &r); err != nil {
		return r, err
	}
	rows, err := store.Select[checkpointRow](ctx, db, `SELECT * FROM audit_checkpoints ORDER BY size`)
	if err != nil {
		return r, err
	}
	notes := anchored
	for _, c := range rows {
		notes = append(notes, c.Note)
	}
	for _, text := range notes {
		r.Checkpoints++
		n, err := note.Open([]byte(text), note.VerifierList(verifier))
		if err != nil {
			r.problem("a checkpoint has an invalid signature: %v", err)
			continue
		}
		size, root, err := parseTree(n.Text)
		if err != nil {
			r.problem("a checkpoint cannot be read: %v", err)
			continue
		}
		if size > h.Size {
			r.problem("a signed checkpoint covers %d events but the log holds %d: events were removed from the end", size, h.Size)
			continue
		}
		if got, err := tlog.TreeHash(size, tree); err != nil || got != root {
			r.problem("the first %d events do not match the signed checkpoint", size)
		}
	}
	return r, nil
}

// rebuild computes every inner hash again from the leaf hashes, so that a
// forged inner hash cannot hide a change.
func rebuild(ctx context.Context, db *store.DB, size int64, r *Report) (hashMap, error) {
	tree := make(hashMap, tlog.StoredHashCount(size))
	const page = 10_000
	for from := int64(0); from < size; from += page {
		to := min(from+page, size)
		rows, err := store.Select[hashRow](ctx, db, `SELECT idx, hash FROM audit_hashes WHERE idx >= ? AND idx < ? ORDER BY idx`,
			tlog.StoredHashIndex(0, from), tlog.StoredHashIndex(0, to))
		if err != nil {
			return nil, err
		}
		stored := make(map[int64]string, len(rows))
		for _, row := range rows {
			stored[row.Index] = row.Hash
		}
		for seq := from; seq < to; seq++ {
			idx := tlog.StoredHashIndex(0, seq)
			leaf, err := tlog.ParseHash(stored[idx])
			if err != nil {
				r.problem("the hash of event %d is missing or damaged", seq)
			}
			hashes, err := tlog.StoredHashesForRecordHash(seq, leaf, tree)
			if err != nil {
				return nil, err
			}
			for j, sum := range hashes {
				tree[idx+int64(j)] = sum
				if stored[idx+int64(j)] != sum.String() {
					r.problem("tree hash %d does not match its children", idx+int64(j))
				}
			}
		}
	}
	return tree, nil
}

func verifyEvents(ctx context.Context, db *store.DB, h head, tree hashMap, r *Report) error {
	const page = 5_000
	next, prev := int64(0), ""
	for {
		rows, err := store.Select[Row](ctx, db, `SELECT `+store.Columns[Row]()+` FROM audit_events WHERE seq >= ? ORDER BY seq LIMIT ?`, next, page)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if r.Checked > 0 && row.Seq != next {
				r.problem("events %d to %d are missing", next, row.Seq-1)
				prev = ""
			}
			leaf := tlog.RecordHash([]byte(row.Record))
			if tree[tlog.StoredHashIndex(0, row.Seq)] != leaf {
				r.problem("event %d was changed after it was recorded", row.Seq)
			}
			if err := matchColumns(row, prev); err != nil {
				r.problem("event %d: %v", row.Seq, err)
			}
			prev, next = leaf.String(), row.Seq+1
			r.Checked++
		}
		if len(rows) < page {
			break
		}
	}
	if r.Checked > 0 && next != h.Size {
		r.problem("events %d to %d are missing", next, h.Size-1)
	}
	return nil
}

// SplitNotes separates the signed notes of a checkpoint file.
func SplitNotes(file string) []string {
	var notes []string
	for part := range strings.SplitSeq(file, origin+"\n") {
		if strings.TrimSpace(part) != "" {
			notes = append(notes, origin+"\n"+strings.TrimRight(part, "\n")+"\n")
		}
	}
	return notes
}
