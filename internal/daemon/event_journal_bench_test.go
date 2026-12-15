package daemon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func BenchmarkJournalAppendLatency(b *testing.B) {
	for _, concurrency := range []int{1, 8, 32} {
		for _, blockSize := range []int{256, 32 << 10} {
			for _, mode := range []string{"Append", "Checkpoint"} {
				name := fmt.Sprintf("Executions%d/Block%d/%s", concurrency, blockSize, mode)
				b.Run(name, func(b *testing.B) {
					benchmarkJournalAppendLatency(b, concurrency, blockSize, mode == "Checkpoint")
				})
			}
		}
	}
}

type emptyJournalOwner struct{}

func (emptyJournalOwner) Owned(context.Context, string) ([]string, error) { return nil, nil }

func benchmarkJournalAppendLatency(b *testing.B, concurrency, blockSize int, checkpoint bool) {
	dir := b.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	j, err := OpenJournal(dir, "journal-benchmark")
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := j.Close(); err != nil {
			b.Error(err)
		}
	}()
	store := New(nil)
	if err := store.Recover(b.Context(), j, emptyJournalOwner{}); err != nil {
		b.Fatal(err)
	}
	block := bytes.Repeat([]byte("x"), blockSize)
	logs := make([]*eventLog, concurrency)
	starts := make([]chan struct{}, concurrency)
	results := make(chan time.Duration, concurrency)
	var workers sync.WaitGroup
	defer func() {
		for _, start := range starts {
			if start != nil {
				close(start)
			}
		}
		workers.Wait()
	}()
	for i := range concurrency {
		log := newEventLog()
		log.keepTail = true
		if checkpoint {
			for range MaxOutputBytes / blockSize {
				log.appendOutput(EventStdout, block)
			}
		}
		log.journal = &eventJournal{store: j, name: fmt.Sprintf("sbx_bench-exe_%d.events", i)}
		if err := log.journal.checkpoint(log.retainedCheckpoint()); err != nil {
			b.Fatal(err)
		}
		logs[i] = log
		start := make(chan struct{})
		starts[i] = start
		workers.Go(func() {
			for range start {
				if checkpoint {
					log.journal.changes = 2 * MaxOutputEvents
				}
				t := time.Now()
				log.appendOutput(EventStdout, block)
				results <- time.Since(t)
			}
		})
	}
	clear(store.metrics.timings)
	b.ReportAllocs()
	b.SetBytes(int64(blockSize * concurrency))
	samples := make([]time.Duration, 0, 4096)
	var errors int
	for b.Loop() {
		w := logs[0].journal
		if !checkpoint && (w.size+2*blockSize+128 > maxEventJournalBytes || w.changes == 2*MaxOutputEvents) {
			b.StopTimer()
			for _, log := range logs {
				if err := log.journal.checkpoint(log.retainedCheckpoint()); err != nil {
					b.Fatal(err)
				}
			}
			b.StartTimer()
		}
		for _, start := range starts {
			start <- struct{}{}
		}
		for range concurrency {
			samples = append(samples, <-results)
		}
		for _, log := range logs {
			if log.failure != nil {
				errors++
			}
		}
		if errors != 0 {
			b.Fatalf("%d failed writes: %v", errors, j.health())
		}
	}
	b.ReportMetric(float64(errors), "errors")
	b.ReportMetric(float64(len(samples))/b.Elapsed().Seconds(), "writes/s")
	slices.Sort(samples)
	for _, percentile := range []int{50, 95, 99} {
		i := (len(samples)*percentile+99)/100 - 1
		b.ReportMetric(float64(samples[i].Nanoseconds()), fmt.Sprintf("p%d-writer-ns", percentile))
	}
	for _, family := range []string{"lock_wait", "sync"} {
		var elapsed float64
		var count uint64
		for key, row := range store.metrics.timings {
			if strings.HasPrefix(key, "execlet_journal_"+family+"_seconds{") &&
				(checkpoint || strings.HasSuffix(key, `{operation="append"}`)) {
				elapsed += row.sum
				count += row.count
			}
		}
		if count > 0 {
			b.ReportMetric(1e9*elapsed/float64(len(samples)), family+"-ns/write")
		}
	}
}
