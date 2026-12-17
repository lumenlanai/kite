package cache

import "sync"

// Pending holds process-local work until its owner consumes or removes it.
// Its zero value is ready to use. A Pending must not be copied after first use.
type Pending[K comparable, V any] struct {
	mu     sync.Mutex
	values map[K]V
}

func (p *Pending[K, V]) Store(key K, value V) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.values == nil {
		p.values = make(map[K]V)
	}
	p.values[key] = value
}

func (p *Pending[K, V]) Load(key K) (V, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	value, ok := p.values[key]
	return value, ok
}

func (p *Pending[K, V]) LoadAndDelete(key K) (V, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	value, ok := p.values[key]
	delete(p.values, key)
	return value, ok
}

func (p *Pending[K, V]) LoadOrStore(key K, value V) (V, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if current, ok := p.values[key]; ok {
		return current, true
	}
	if p.values == nil {
		p.values = make(map[K]V)
	}
	p.values[key] = value
	return value, false
}

func (p *Pending[K, V]) Delete(key K) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.values, key)
}
