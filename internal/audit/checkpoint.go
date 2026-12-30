package audit

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"slices"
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
		var size, last int64
		if err := store.Scalar(ctx, tx, &size, `SELECT size FROM audit_head WHERE id = 1`); err != nil {
			return err
		}
		if err := store.Scalar(ctx, tx, &last, `SELECT COALESCE(MAX(size), 0) FROM audit_checkpoints`); err != nil || size == last {
			return err
		}
		tree, err := loadFrontier(ctx, tx, size)
		if err != nil {
			return err
		}
		root, err := tlog.TreeHash(size, tree)
		if err != nil {
			return err
		}
		if signed, err = note.Sign(&note.Note{Text: formatTree(size, root)}, s); err != nil {
			return err
		}
		return store.Insert(ctx, tx, "audit_checkpoints", checkpointRow{size, root.String(), string(signed), store.Now()})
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
// The log can be written to meanwhile, and its length does not matter for the
// memory that this needs. Anchored holds signed notes kept outside the
// database, if any.
func Verify(ctx context.Context, db *store.DB, vkey string, anchored []string) (Report, error) {
	r := Report{Problems: []string{}}
	verifier, err := note.NewVerifier(vkey)
	if err != nil {
		return r, err
	}
	// The log goes on growing, so what refers to its length is read first.
	rows, err := store.Select[checkpointRow](ctx, db, `SELECT `+store.Columns[checkpointRow]()+` FROM audit_checkpoints ORDER BY size`)
	if err != nil {
		return r, err
	}
	if err := store.Scalar(ctx, db, &r.Events, `SELECT size FROM audit_head WHERE id = 1`); err != nil {
		return r, err
	}
	notes := slices.Clone(anchored)
	for _, c := range rows {
		notes = append(notes, c.Note)
	}
	signed := r.open(notes, verifier)
	const page = 5_000
	tree := make(hashMap)      // the roots of the complete subtrees so far
	next, prev := int64(0), "" // what the next stored event should be, and follow
	for from := int64(0); from < r.Events; from += page {
		to := min(from+page, r.Events)
		stored, err := loadHashes(ctx, db, from, to)
		if err != nil {
			return r, err
		}
		events, err := store.Select[Row](ctx, db, `SELECT `+store.Columns[Row]()+` FROM audit_events WHERE seq >= ? AND seq < ? ORDER BY seq`, from, to)
		if err != nil {
			return r, err
		}
		for seq := from; seq < to; seq++ {
			leaf, err := r.grow(tree, seq, stored)
			if err != nil {
				return r, err
			}
			for len(signed) > 0 && signed[0].size <= seq+1 {
				if root, err := tlog.TreeHash(seq+1, tree); err != nil || signed[0] != (signedTree{seq + 1, root}) {
					r.problem("the first %d events do not match the signed checkpoint", signed[0].size)
				}
				signed = signed[1:]
			}
			if len(events) == 0 || events[0].Seq != seq {
				continue
			}
			row := events[0]
			events = events[1:]
			// The oldest events may have been removed, but not some in between.
			if r.Checked > 0 && seq != next {
				r.problem("events %d to %d are missing", next, seq-1)
				prev = ""
			}
			hash := tlog.RecordHash([]byte(row.Record))
			if hash != leaf {
				r.problem("event %d was changed after it was recorded", seq)
			}
			if err := matchColumns(row, prev); err != nil {
				r.problem("event %d: %v", seq, err)
			}
			prev, next = hash.String(), seq+1
			r.Checked++
		}
	}
	if r.Checked > 0 && next != r.Events {
		r.problem("events %d to %d are missing", next, r.Events-1)
	}
	return r, nil
}

// signedTree is the content of a checkpoint.
type signedTree struct {
	size int64
	root tlog.Hash
}

// open returns the trees that were signed, smallest first.
func (r *Report) open(notes []string, verifier note.Verifier) []signedTree {
	r.Checkpoints = int64(len(notes))
	trees := make([]signedTree, 0, len(notes))
	for _, text := range notes {
		n, err := note.Open([]byte(text), note.VerifierList(verifier))
		if err != nil {
			r.problem("a checkpoint has an invalid signature: %v", err)
			continue
		}
		size, root, err := parseTree(n.Text)
		switch {
		case err != nil:
			r.problem("a checkpoint cannot be read: %v", err)
		case size > r.Events:
			r.problem("a signed checkpoint covers %d events but the log holds %d: events were removed from the end", size, r.Events)
		default:
			trees = append(trees, signedTree{size, root})
		}
	}
	slices.SortFunc(trees, func(a, b signedTree) int { return cmp.Compare(a.size, b.size) })
	return trees
}

// loadHashes returns the stored hashes that belong to a range of events.
func loadHashes(ctx context.Context, db *store.DB, from, to int64) (map[int64]string, error) {
	rows, err := store.Select[hashRow](ctx, db, `SELECT idx, hash FROM audit_hashes WHERE idx >= ? AND idx < ?`, tlog.StoredHashIndex(0, from), tlog.StoredHashIndex(0, to))
	stored := make(map[int64]string, len(rows))
	for _, row := range rows {
		stored[row.Index] = row.Hash
	}
	return stored, err
}

// grow adds the leaf of an event to the tree and returns it. The inner hashes
// that it completes are computed again, so that a forged one cannot hide a
// change.
func (r *Report) grow(tree hashMap, seq int64, stored map[int64]string) (tlog.Hash, error) {
	first := tlog.StoredHashIndex(0, seq)
	leaf, err := tlog.ParseHash(stored[first])
	if err != nil {
		r.problem("the hash of event %d is missing or damaged", seq)
	}
	hashes, err := tlog.StoredHashesForRecordHash(seq, leaf, tree)
	if err != nil {
		return leaf, err
	}
	for level, sum := range hashes {
		if level == 0 {
			continue
		}
		if stored[first+int64(level)] != sum.String() {
			r.problem("tree hash %d does not match its children", first+int64(level))
		}
		delete(tree, tlog.StoredHashIndex(level-1, seq>>(level-1)-1)) // it is part of a larger subtree now
	}
	top := len(hashes) - 1
	tree[first+int64(top)] = hashes[top]
	return leaf, nil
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
