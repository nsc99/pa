package outbox

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsc99/pa/internal/dbtest"
	"github.com/nsc99/pa/internal/telegram"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

type fake struct {
	mu        sync.Mutex
	failSends int
	reject    string // sendMessage bodies containing this get 400
	sent      []string
	getMe     int
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/getMe") {
		f.getMe++
		_, _ = io.WriteString(w, `{"ok":true,"result":{"id":1}}`)
		return
	}
	if f.failSends > 0 {
		f.failSends--
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if f.reject != "" && strings.Contains(string(body), f.reject) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`)
		return
	}
	f.sent = append(f.sent, string(body))
	_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":9}}`)
}

func (f *fake) snapshot() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent), f.getMe
}

func TestSenderDeliversInOrderAndRetries(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	tg := &fake{failSends: 1}
	server := httptest.NewServer(tg)
	defer server.Close()
	var healthy sync.WaitGroup
	healthy.Add(1)
	var once sync.Once
	s := &Sender{
		Pool: pool, Telegram: &telegram.Client{BaseURL: server.URL, Token: "1:t", HTTP: server.Client()}, ChatID: 7,
		Interval: 20 * time.Millisecond, HealthEvery: time.Hour,
		OnHealthy: func(time.Time) { once.Do(healthy.Done) },
	}
	for _, text := range []string{"first", "second"} {
		if _, err := Enqueue(ctx, pool, text, "test:1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Enqueue(ctx, pool, "  ", ""); err == nil {
		t.Fatal("empty message accepted")
	}

	// The first send fails: nothing is recorded, nothing is healthy.
	if pending, err := s.Deliver(ctx); err == nil || !pending {
		t.Fatalf("expected a failed delivery, got pending %v err %v", pending, err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()
	healthy.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if sent, _ := tg.snapshot(); sent == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("messages not delivered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if !strings.Contains(tg.sent[0], `"text":"first"`) || !strings.Contains(tg.sent[1], `"text":"second"`) || !strings.Contains(tg.sent[0], `"chat_id":7`) {
		t.Fatalf("sent %v", tg.sent)
	}
	var unsent, withID int
	if err := pool.QueryRow(ctx, `select count(*) filter (where sent_at is null), count(*) filter (where telegram_message_id = 9) from outbox`).Scan(&unsent, &withID); err != nil || unsent != 0 || withID != 2 {
		t.Fatalf("unsent %d, recorded %d, %v", unsent, withID, err)
	}
}

func TestIdleSenderChecksTelegramOnlyWhenQueueIsEmpty(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	tg := &fake{failSends: 1 << 30} // every send fails
	server := httptest.NewServer(tg)
	defer server.Close()
	var mu sync.Mutex
	var healthyCalls int
	s := &Sender{
		Pool: pool, Telegram: &telegram.Client{BaseURL: server.URL, Token: "1:t", HTTP: server.Client()}, ChatID: 7,
		Interval: 10 * time.Millisecond, HealthEvery: 0,
		OnHealthy: func(time.Time) { mu.Lock(); healthyCalls++; mu.Unlock() },
	}
	if _, err := Enqueue(ctx, pool, "stuck", ""); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	s.Run(runCtx)
	if _, getMe := tg.snapshot(); getMe != 0 || healthyCalls != 0 {
		t.Fatalf("a stuck queue must not look healthy: getMe %d, healthy %d", getMe, healthyCalls)
	}

	if _, err := pool.Exec(ctx, `delete from outbox`); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	s.Run(runCtx)
	if _, getMe := tg.snapshot(); getMe == 0 || healthyCalls == 0 {
		t.Fatalf("idle sender did not check Telegram: getMe %d, healthy %d", getMe, healthyCalls)
	}
}

// A message Telegram rejects for good is marked failed and does not block
// the messages queued after it.
func TestRejectedMessageIsMarkedFailedAndDeliveryMovesOn(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	tg := &fake{reject: "rejected"}
	server := httptest.NewServer(tg)
	defer server.Close()
	failed := 0
	s := &Sender{
		Pool: pool, Telegram: &telegram.Client{BaseURL: server.URL, Token: "1:t", HTTP: server.Client()}, ChatID: 7,
		OnFailed: func() { failed++ },
	}
	for _, text := range []string{"rejected", "after"} {
		if _, err := Enqueue(ctx, pool, text, ""); err != nil {
			t.Fatal(err)
		}
	}
	if pending, err := s.Deliver(ctx); err != nil || pending {
		t.Fatalf("deliver: pending %v, %v", pending, err)
	}
	if sent, _ := tg.snapshot(); sent != 1 || !strings.Contains(tg.sent[0], `"text":"after"`) || failed != 1 {
		t.Fatalf("sent %v, failed %d", tg.sent, failed)
	}
	var errText string
	if err := pool.QueryRow(ctx, `select error from outbox where text = 'rejected' and failed_at is not null and sent_at is null`).Scan(&errText); err != nil || !strings.Contains(errText, "400") || strings.Contains(errText, "1:t") {
		t.Fatalf("failed row: %q, %v", errText, err)
	}
	// 5xx stays a retry, not a failure.
	tg.mu.Lock()
	tg.failSends = 1
	tg.mu.Unlock()
	if _, err := Enqueue(ctx, pool, "retry me", ""); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.Deliver(ctx); err == nil || !pending || failed != 1 {
		t.Fatalf("502 should be retried: pending %v, %v, failed %d", pending, err, failed)
	}
}

// Notify delivers at once instead of waiting for the next poll.
func TestNotifyWakesSender(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	tg := &fake{}
	server := httptest.NewServer(tg)
	defer server.Close()
	s := &Sender{
		Pool: pool, Telegram: &telegram.Client{BaseURL: server.URL, Token: "1:t", HTTP: server.Client()}, ChatID: 7,
		Interval: time.Hour, HealthEvery: time.Hour,
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	// Wait for the first pass (it ends with getMe) so delivery below can only
	// come from Notify.
	waitFor(t, func() bool { _, getMe := tg.snapshot(); return getMe == 1 })
	for i := range 2 { // after a successful pass, the next Notify works too
		if _, err := Enqueue(ctx, pool, "now", ""); err != nil {
			t.Fatal(err)
		}
		s.Notify()
		waitFor(t, func() bool { sent, _ := tg.snapshot(); return sent == i+1 })
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
