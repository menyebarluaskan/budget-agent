package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeTelegramBot struct {
	start func(ctx context.Context) error
}

func (f fakeTelegramBot) Start(ctx context.Context) error {
	return f.start(ctx)
}

func TestRedactSecret(t *testing.T) {
	token := "123456:ABCDEF-secret"
	got := redactSecret(`Post "https://api.telegram.org/bot123456:ABCDEF-secret/getMe": lookup failed`, token)
	if strings.Contains(got, token) {
		t.Fatalf("token leaked in redacted string: %q", got)
	}
	if !strings.Contains(got, "[redacted]") {
		t.Fatalf("expected [redacted] placeholder, got %q", got)
	}
}

func TestRunTelegramWithRetryConnectsAfterTransientFailures(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attempts atomic.Int32
	started := make(chan struct{})
	token := "999999:TOP_SECRET"

	done := make(chan struct{})
	go func() {
		defer close(done)
		runTelegramWithRetry(ctx, logger, token, func() (telegramRunner, error) {
			if attempts.Add(1) < 3 {
				return nil, errors.New("Post https://api.telegram.org/bot" + token + "/getMe: dns fail")
			}
			return fakeTelegramBot{start: func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}}, nil
		}, 5*time.Millisecond, 20*time.Millisecond)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Telegram bot to start after retries")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retry loop to stop after cancel")
	}

	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
	if strings.Contains(logBuf.String(), token) {
		t.Fatalf("bot token leaked into logs: %s", logBuf.String())
	}
}

func TestRunTelegramWithRetryRestartsAfterUnexpectedExit(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var starts atomic.Int32
	secondStarted := make(chan struct{})

	done := make(chan struct{})
	go func() {
		defer close(done)
		runTelegramWithRetry(ctx, logger, "secret", func() (telegramRunner, error) {
			return fakeTelegramBot{start: func(ctx context.Context) error {
				n := starts.Add(1)
				if n == 1 {
					return errors.New("updates channel closed")
				}
				close(secondStarted)
				<-ctx.Done()
				return ctx.Err()
			}}, nil
		}, 5*time.Millisecond, 20*time.Millisecond)
	}()

	select {
	case <-secondStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Telegram bot restart")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retry loop exit")
	}

	if got := starts.Load(); got != 2 {
		t.Errorf("starts = %d, want 2", got)
	}
}

func TestRunTelegramWithRetryStopsOnCancel(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		runTelegramWithRetry(ctx, logger, "secret", func() (telegramRunner, error) {
			cancel()
			return nil, errors.New("transient error")
		}, 50*time.Millisecond, 100*time.Millisecond)
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("retry loop did not exit promptly after context cancel")
	}
}
