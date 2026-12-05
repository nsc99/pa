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
