package cloudinary

import (
	"context"
	"hash/fnv"
	"sync"

	"github.com/IbiliAze/storelet/internal/domain"
)

// lanes are how requests hear of the files that this storelet moves. On its way a
// file is in neither place, and it comes back if the move fails. Files share a
// lane, so that none has to be remembered: at worst, somebody waits for a move
// that was not theirs. Whoever has the turn in one must not wait for another.
type lanes [1024]lane

type lane struct {
	mu    sync.Mutex
	busy  bool
	ended chan struct{} // closed when a move ends, and the next one gets another
}

func newLanes() *lanes {
	var all lanes
	for i := range all {
		all[i].ended = make(chan struct{})
	}
	return &all
}

func (all *lanes) of(p domain.Path) *lane {
	h := fnv.New32a()
	_, _ = h.Write([]byte(p.String()))
	return &all[h.Sum32()%uint32(len(all))]
}

// look says whether a file is on its way, and gives what closes when that move
// ends, or else the next.
func (l *lane) look() (busy bool, ended <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.busy, l.ended
}

// turn waits until nobody moves anything here, and keeps others from it until
// done is called.
func (l *lane) turn(ctx context.Context) (done func(), err error) {
	for {
		l.mu.Lock()
		busy, ended := l.busy, l.ended
		l.busy = true
		l.mu.Unlock()
		if !busy {
			return l.end, nil
		}
		select {
		case <-ended:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (l *lane) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	close(l.ended)
	l.busy, l.ended = false, make(chan struct{})
}
