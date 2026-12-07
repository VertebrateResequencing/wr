/*******************************************************************************
 * Copyright (c) 2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 *
 * Permission is hereby granted, free of charge, to any person obtaining
 * a copy of this software and associated documentation files (the
 * "Software"), to deal in the Software without restriction, including
 * without limitation the rights to use, copy, modify, merge, publish,
 * distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to
 * the following conditions:
 *
 * The above copyright notice and this permission notice shall be included
 * in all copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
 * EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
 * MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
 * IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
 * CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
 * TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 ******************************************************************************/

package jobqueue

// This file holds eachInOrder, which calls a use with what a load returns of
// each of n items in order, running up to a number of loads at once ahead of
// the use, and the loadAhead it does that with. History queries read and
// decompress segment record blocks with it (see histIndex.eachRecordOf).

import "sync"

// loaded is what a load of eachInOrder's returned.
type loaded[T any] struct {
	v   T
	err error
}

// eachInOrder calls use with what load returns of each i from 0 to n-1, in
// order, calling load for up to ahead of them at once, ahead of use, and
// returns the first error of either, after which it calls neither again. It
// returns only once no load it called is running. A load running ahead while
// use is called may begin before a use that fails returns.
func eachInOrder[T any](n, ahead int, load func(i int) (T, error), use func(i int, v T) error) error {
	if ahead <= 1 || n <= 1 {
		return eachSerially(n, load, use)
	}

	l := &loadAhead[T]{results: make([]chan loaded[T], n), slots: make(chan struct{}, ahead),
		stop: make(chan struct{})}

	for i := range l.results {
		l.results[i] = make(chan loaded[T], 1)
	}

	l.wg.Go(func() { l.dispatch(load) })

	err := l.useInOrder(use)

	l.halt()
	l.wg.Wait()

	return err
}

// eachSerially is eachInOrder calling load for one at a time.
func eachSerially[T any](n int, load func(i int) (T, error), use func(i int, v T) error) error {
	for i := range n {
		v, err := load(i)
		if err == nil {
			err = use(i, v)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// loadAhead is what eachInOrder loads ahead with: the result of each load, a
// slot for each load running or loaded and not yet used, and stop, closed
// once eachInOrder calls use no more. Each load runs under mu's read lock, and
// not at all once halt has set stopped under the write lock, so none begins
// once eachInOrder has its first error.
type loadAhead[T any] struct {
	results []chan loaded[T]
	slots   chan struct{}
	stop    chan struct{}
	wg      sync.WaitGroup
	mu      sync.RWMutex
	stopped bool
}

// halt stops l: dispatch starts no more loads, and none it started that has
// not yet begun calls load. It returns once no load is running.
func (l *loadAhead[T]) halt() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.stopped = true
	close(l.stop)
}

// dispatch calls load for each i in order in a goroutine of its own, once a
// slot is free, until l stops.
func (l *loadAhead[T]) dispatch(load func(i int) (T, error)) {
	for i := range l.results {
		select {
		case l.slots <- struct{}{}:
		case <-l.stop:
			return
		}

		l.wg.Go(func() {
			l.mu.RLock()
			defer l.mu.RUnlock()

			if l.stopped {
				return
			}

			v, err := load(i)
			l.results[i] <- loaded[T]{v: v, err: err}
		})
	}
}

// useInOrder calls use with each load's result in order, freeing its slot,
// until a load or use fails, returning its error. A failed load's slot is not
// freed, so no load is started with it.
func (l *loadAhead[T]) useInOrder(use func(i int, v T) error) error {
	for i, result := range l.results {
		r := <-result
		if r.err != nil {
			return r.err
		}

		<-l.slots

		if err := use(i, r.v); err != nil {
			return err
		}
	}

	return nil
}
