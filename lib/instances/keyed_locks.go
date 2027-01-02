package instances

import "sync"

type keyedLocks struct {
	mu      sync.Mutex
	entries map[string]*keyedLock
}

type keyedLock struct {
	mu   sync.RWMutex
	refs int
}

// Count waiters as well as holders so the mutex cannot be replaced while
// another caller is waiting to lock it. Release the reference after unlocking.
func (l *keyedLocks) retain(key string) (*sync.RWMutex, func()) {
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*keyedLock)
	}
	lock := l.entries[key]
	if lock == nil {
		lock = &keyedLock{}
		l.entries[key] = lock
	}
	lock.refs++
	l.mu.Unlock()

	return &lock.mu, func() {
		l.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(l.entries, key)
		}
		l.mu.Unlock()
	}
}
