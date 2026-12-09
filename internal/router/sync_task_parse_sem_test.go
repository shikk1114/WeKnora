package router

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
)

func TestSyncTaskExecutorBoundsDocumentParseConcurrency(t *testing.T) {
	executor := NewSyncTaskExecutor()
	executor.parseSem = make(chan struct{}, 2)

	var active int32
	var peak int32
	var finished int32
	done := make(chan struct{})
	executor.RegisterHandler(types.TypeDocumentProcess, func(context.Context, *asynq.Task) error {
		current := atomic.AddInt32(&active, 1)
		for {
			prev := atomic.LoadInt32(&peak)
			if current <= prev || atomic.CompareAndSwapInt32(&peak, prev, current) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		atomic.AddInt32(&active, -1)
		if atomic.AddInt32(&finished, 1) == 5 {
			close(done)
		}
		return nil
	})

	for i := 0; i < 5; i++ {
		if _, err := executor.Enqueue(asynq.NewTask(types.TypeDocumentProcess, nil)); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for document tasks")
	}
	if got := atomic.LoadInt32(&peak); got > 2 {
		t.Fatalf("peak concurrency = %d, want <= 2", got)
	}
	if got := atomic.LoadInt32(&peak); got < 2 {
		t.Fatalf("peak concurrency = %d, want the cap to actually be used", got)
	}
}

func TestSyncTaskExecutorDoesNotThrottleOtherTaskTypes(t *testing.T) {
	executor := NewSyncTaskExecutor()
	executor.parseSem = make(chan struct{}, 1)
	// A document task holds the only slot; a different task type must still run.
	executor.RegisterHandler(types.TypeDocumentProcess, func(context.Context, *asynq.Task) error {
		time.Sleep(80 * time.Millisecond)
		return nil
	})
	ran := make(chan struct{})
	executor.RegisterHandler("test:other", func(context.Context, *asynq.Task) error {
		close(ran)
		return nil
	})

	if _, err := executor.Enqueue(asynq.NewTask(types.TypeDocumentProcess, nil)); err != nil {
		t.Fatalf("enqueue document: %v", err)
	}
	if _, err := executor.Enqueue(asynq.NewTask("test:other", nil)); err != nil {
		t.Fatalf("enqueue other: %v", err)
	}

	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("non-document task was blocked by the parse semaphore")
	}
}

func TestLiteParseConcurrencyFallback(t *testing.T) {
	t.Setenv("WEKNORA_LITE_PARSE_CONCURRENCY", "")
	if got := liteParseConcurrency(); got != defaultLiteParseConcurrency {
		t.Fatalf("empty env = %d, want %d", got, defaultLiteParseConcurrency)
	}
	t.Setenv("WEKNORA_LITE_PARSE_CONCURRENCY", "2")
	if got := liteParseConcurrency(); got != 2 {
		t.Fatalf("valid env = %d, want 2", got)
	}
	t.Setenv("WEKNORA_LITE_PARSE_CONCURRENCY", "nope")
	if got := liteParseConcurrency(); got != defaultLiteParseConcurrency {
		t.Fatalf("invalid env = %d, want fallback %d", got, defaultLiteParseConcurrency)
	}
	t.Setenv("WEKNORA_LITE_PARSE_CONCURRENCY", "0")
	if got := liteParseConcurrency(); got != defaultLiteParseConcurrency {
		t.Fatalf("zero env = %d, want fallback %d", got, defaultLiteParseConcurrency)
	}
}
