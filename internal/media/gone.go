package media

import (
	"sync"
	"time"
)

// 2026-12-16 scan (misakano workbuddy2api-panel f9e1a25e): a media model with
// no route in this realm is answered 14401 ("route config not found"). The
// caller-facing media list kept advertising it, so every retry paid the same
// dead upstream call. The server marks the logical model gone for this realm
// for a short TTL after a 14401 and hides it from /v1/media/models.
const modelGoneTTL = 30 * time.Minute

var (
	modelGoneMu sync.Mutex
	modelGone   = map[string]time.Time{} // key: id|realm
)

// MarkGone records that the logical media model id has no route in realm for
// the next 30 minutes. The realm defaults to cn (WorkBuddy CN is the pool that
// carries most media entries).
func MarkGone(id, realm string) {
	if id == "" {
		return
	}
	if realm == "" {
		realm = "cn"
	}
	modelGoneMu.Lock()
	modelGone[id+"|"+realm] = time.Now().Add(modelGoneTTL)
	modelGoneMu.Unlock()
}

// IsGone reports whether the logical media model was recently answered 14401
// in this realm.
func IsGone(id, realm string) bool {
	if id == "" {
		return false
	}
	if realm == "" {
		realm = "cn"
	}
	key := id + "|" + realm
	modelGoneMu.Lock()
	defer modelGoneMu.Unlock()
	until, ok := modelGone[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(modelGone, key)
		return false
	}
	return true
}

// ModelGone reports whether every channel of the logical model is currently
// marked gone for its realm.
func ModelGone(m Model) bool {
	if len(m.Upstream) == 0 {
		return false
	}
	for ch := range m.Upstream {
		realm := ""
		if m.Realm != nil {
			realm = m.Realm[ch]
		}
		if !IsGone(m.ID, realm) {
			return false
		}
	}
	return true
}

// ResetGone clears the registry (tests).
func ResetGone() {
	modelGoneMu.Lock()
	modelGone = map[string]time.Time{}
	modelGoneMu.Unlock()
}
