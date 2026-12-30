package gateway

import (
	"container/list"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/session"
)

// answers keeps the answers to requests that would get the same answer again:
// without tools, streaming, or randomness. Agents never share answers. A nil
// value keeps nothing.
type answers struct {
	mu     sync.Mutex
	byKey  map[string]*list.Element
	recent *list.List // newest first
	size   int
}

type kept struct {
	key  string
	at   time.Time
	body []byte
	used llm.Tokens
}

const (
	keepAnswers  = 10 * time.Minute
	maxKeptBytes = 64 << 20
)

func newAnswers() *answers {
	return &answers{byKey: make(map[string]*list.Element), recent: list.New()}
}

// key returns the key of a request, or "" when its answer must not be reused.
func (a *answers) key(agentID, deploymentID string, r *llm.Request, body []byte) string {
	if a == nil || r.Stream || len(r.Tools) > 0 || r.N > 1 || r.Temperature == nil || *r.Temperature != 0 {
		return ""
	}
	return session.Digest(agentID, deploymentID, string(body))
}

func (a *answers) get(key string) (kept, bool) {
	if key == "" {
		return kept{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.byKey[key]
	if e == nil {
		return kept{}, false
	}
	k := e.Value.(kept)
	if time.Since(k.at) > keepAnswers {
		a.drop(e)
		return kept{}, false
	}
	a.recent.MoveToFront(e)
	return k, true
}

func (a *answers) put(key string, k kept) {
	if key == "" {
		return
	}
	k.key, k.at = key, time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if e := a.byKey[key]; e != nil {
		a.drop(e)
	}
	a.byKey[key] = a.recent.PushFront(k)
	for a.size += len(k.body); a.size > maxKeptBytes; {
		a.drop(a.recent.Back())
	}
}

func (a *answers) drop(e *list.Element) {
	k := a.recent.Remove(e).(kept)
	delete(a.byKey, k.key)
	a.size -= len(k.body)
}
