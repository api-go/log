package log

import "sync"

// The FIFO lists share one fixed pool. A busy destination can use any free
// slot. Only the owning worker removes entries; no I/O runs under mu.
type queueSlot struct {
	data logPayload
	next *queueSlot
}
type workerLane struct {
	first, last *queueSlot
	ready       chan struct{}
}
type workerQueue struct {
	closed         bool
	mu             sync.Mutex
	space          *sync.Cond
	free           *queueSlot
	capacity, used int
	lanes          []workerLane
}

func newWorkerQueue(n, size int) *workerQueue {
	q := &workerQueue{capacity: size, lanes: make([]workerLane, n)}
	q.space = sync.NewCond(&q.mu)
	slots := make([]queueSlot, size)
	for i := range slots {
		slots[i].next = q.free
		q.free = &slots[i]
	}
	for i := range q.lanes {
		q.lanes[i].ready = make(chan struct{}, 1)
	}
	return q
}

func (q *workerQueue) push(p logPayload, block bool) bool {
	index := 0
	if p.file != nil {
		index = p.file.slot % len(q.lanes)
	}
	l := &q.lanes[index]
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.free == nil {
		if !block {
			return false
		}
		q.space.Wait()
	}
	item := q.free
	q.free = item.next
	item.data, item.next = p, nil
	q.used++
	if l.last == nil {
		l.first = item
		l.ready <- struct{}{}
	} else {
		l.last.next = item
	}
	l.last = item
	return true
}

// Each nonempty list has exactly one pending or consumed wakeup.
func (q *workerQueue) take(index int, batch []logPayload) (int, bool) {
	l := &q.lanes[index]
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for n < len(batch) && l.first != nil {
		item := l.first
		l.first = item.next
		batch[n] = item.data
		item.data = logPayload{}
		item.next = q.free
		q.free = item
		n++
	}
	if l.first == nil {
		l.last = nil
	} else {
		l.ready <- struct{}{}
	}
	q.used -= n
	for range n {
		q.space.Signal()
	}
	return n, q.closed && l.first == nil
}
func (q *workerQueue) pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used
}

func (q *workerQueue) stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	for i := range q.lanes {
		l := &q.lanes[i]
		if l.first == nil {
			l.ready <- struct{}{}
		}
	}
}
