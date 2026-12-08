// Package sched runs background jobs on an interval (the setTimeout/setInterval schedulers of the TS server).
package sched

import (
	"context"
	"log"
	"sync/atomic"
	"time"
)

// Guard makes a job skip a run while the previous one is still going (the TS "running" flags).
type Guard struct{ running atomic.Bool }

// Try runs fn unless a run is already in progress; it reports whether fn ran.
func (g *Guard) Try(fn func()) bool {
	if !g.running.CompareAndSwap(false, true) {
		return false
	}
	defer g.running.Store(false)
	fn()
	return true
}

func (g *Guard) Running() bool { return g.running.Load() }

// Every runs fn after firstDelay and then every interval until ctx is done.
// interval <= 0 disables the job. Overlapping runs are skipped; panics are logged, not fatal.
func Every(ctx context.Context, name string, firstDelay, interval time.Duration, fn func(context.Context)) {
	if interval <= 0 {
		log.Printf("%s: disabled", name)
		return
	}
	var g Guard
	run := func() {
		g.Try(func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("%s: panic: %v", name, r)
				}
			}()
			fn(ctx)
		})
	}
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(firstDelay):
		}
		go run()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				go run()
			}
		}
	}()
}

// Minutes converts a (possibly fractional) number of minutes from config to a duration.
func Minutes(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }

// Seconds converts a number of seconds from config to a duration.
func Seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
