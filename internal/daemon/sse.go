package daemon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

const DefaultSSEWriteTimeout = 10 * time.Second

type sseResponseWriter struct {
	response   http.ResponseWriter
	controller *http.ResponseController
	timeout    time.Duration
	cancel     context.CancelFunc
	workers    sync.WaitGroup
	mu         sync.Mutex
	started    bool
}

func (h *Handler) newSSEStream(parent context.Context, response http.ResponseWriter) (context.Context, *sseResponseWriter) {
	ctx, cancel := context.WithCancel(parent)
	w := &sseResponseWriter{
		response:   response,
		controller: http.NewResponseController(response),
		timeout:    h.sseWriteTimeout,
		cancel:     cancel,
	}
	if h.shuttingDown != nil {
		w.workers.Go(func() {
			select {
			case <-h.shuttingDown:
				cancel()
			case <-ctx.Done():
			}
		})
	}
	return ctx, w
}

func (w *sseResponseWriter) close() {
	w.cancel()
	w.workers.Wait()
	if w.started {
		_ = w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
	}
}

func (w *sseResponseWriter) start(ctx context.Context) error {
	w.response.Header().Set("Content-Type", "text/event-stream")
	w.response.Header().Set("Cache-Control", "no-cache")
	if err := w.write(ctx, nil); err != nil {
		return err
	}
	w.workers.Go(func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := w.write(ctx, []byte(": ping\n\n")); err != nil {
					return
				}
			}
		}
	})
	return nil
}

func (w *sseResponseWriter) write(ctx context.Context, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.flushBatch(data); err != nil {
		w.cancel()
		return err
	}
	return nil
}

func (w *sseResponseWriter) flushBatch(data []byte) error {
	deadlineErr := w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
	if deadlineErr != nil && !errors.Is(deadlineErr, http.ErrNotSupported) {
		return deadlineErr
	}
	if data == nil {
		w.started = true
		w.response.WriteHeader(http.StatusOK)
	} else {
		n, err := w.response.Write(data)
		if err != nil {
			return err
		}
		if n != len(data) {
			return io.ErrShortWrite
		}
	}
	if err := w.controller.Flush(); err != nil {
		return err
	}
	if deadlineErr == nil {
		return w.controller.SetWriteDeadline(time.Time{})
	}
	return nil
}
