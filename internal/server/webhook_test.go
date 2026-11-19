package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/88arya/fitbot/internal/agent"
	"github.com/88arya/fitbot/internal/db"
	"github.com/88arya/fitbot/internal/db/store"
	"github.com/88arya/fitbot/internal/llm"
	"github.com/88arya/fitbot/internal/telnyx"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fakes records what Fitbot sent to Telnyx and OpenAI.
type fakes struct {
	mu       sync.Mutex
	sends    []string
	requests [][]llm.Message
	// hold, if set, keeps sends waiting until it is closed, and llmHold
	// keeps LLM requests waiting.
	hold, llmHold chan struct{}
	// answers, if any, are the LLM's next messages as JSON, in order;
	// after them it answers "reply n".
	answers []string
}

// llmCalls counts the requests the LLM has been sent.
func (f *fakes) llmCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakes) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sends...)
}

// seq makes uniq distinct within this test binary even when the clock has
// not moved, as on Windows, where readings are coarse.
var seq atomic.Int64

// uniq returns a number for test phone numbers and message IDs that differs
// on every call and, with high odds, from earlier runs on the same database.
func uniq() int64 {
	return time.Now().UnixNano()/1000 + seq.Add(1)
}

type harness struct {
	t     *testing.T
	pool  *pgxpool.Pool
	priv  ed25519.PrivateKey
	h     http.Handler
	fakes *fakes
	phone string
	sms   *SMS
}

func newHarness(t *testing.T) *harness {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}

	f := &fakes{}
	telnyxAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Text string }
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		hold := f.hold
		f.mu.Unlock()
		if hold != nil {
			<-hold
		}
		f.mu.Lock()
		f.sends = append(f.sends, req.Text)
		id := fmt.Sprintf("server-out-%d", uniq())
		f.mu.Unlock()
		fmt.Fprintf(w, `{"data":{"id":%q}}`, id)
	}))
	t.Cleanup(telnyxAPI.Close)
	openAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []llm.Message }
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.requests = append(f.requests, req.Messages)
		msg := fmt.Sprintf(`{"role":"assistant","content":"reply %d"}`, len(f.requests))
		if len(f.answers) > 0 {
			msg, f.answers = f.answers[0], f.answers[1:]
		}
		hold := f.llmHold
		f.mu.Unlock()
		if hold != nil {
			<-hold
		}
		fmt.Fprintf(w, `{"choices":[{"message":%s}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`, msg)
	}))
	t.Cleanup(openAI.Close)

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	tc, err := telnyx.New("key", base64.StdEncoding.EncodeToString(pub), "+12505550100")
	if err != nil {
		t.Fatal(err)
	}
	tc.APIURL = telnyxAPI.URL

	// A fresh number per run keeps tests independent without wiping the database.
	phone := fmt.Sprintf("+1999%07d", uniq()%10_000_000)
	q := store.New(pool)
	sms := &SMS{
		Store:  q,
		Telnyx: tc,
		Agent: &agent.Agent{
			Pool:            pool,
			Store:           q,
			LLM:             llm.New(openAI.URL, "key", "test-model", 1, 2),
			DefaultTimezone: "America/Toronto",
			Now:             func() time.Time { return time.Date(2026, 10, 3, 16, 5, 0, 0, time.UTC) },
		},
		AllowedSenders: []string{phone},
	}
	return &harness{t: t, pool: pool, priv: priv, h: New(pool, sms), fakes: f, phone: phone, sms: sms}
}

func (h *harness) post(event map[string]any) int {
	h.t.Helper()
	body, _ := json.Marshal(map[string]any{"data": event})
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/telnyx", bytes.NewReader(body))
	req.Header.Set("Telnyx-Timestamp", ts)
	req.Header.Set("Telnyx-Signature-Ed25519",
		base64.StdEncoding.EncodeToString(ed25519.Sign(h.priv, []byte(ts+"|"+string(body)))))
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec.Code
}

func (h *harness) text(id, body string) int {
	return h.textFrom(h.phone, id, body)
}

func (h *harness) textFrom(phone, id, body string) int {
	return h.post(map[string]any{"event_type": "message.received", "payload": map[string]any{
		"id": id, "text": body, "parts": 1,
		"from": map[string]any{"phone_number": phone},
		"cost": map[string]any{"amount": "0.0025", "currency": "USD"},
	}})
}

// waitSends waits until Fitbot has sent n texts, marked them sent, and
// marked the texts they answer. A text reaches the fake Telnyx before it is
// marked, and tests read messages' rows.
func (h *harness) waitSends(n int) []string {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := h.fakes.sent(); len(s) >= n && h.sending() == 0 && h.waiting() == 0 {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %d sends, got %v", n, h.fakes.sent())
	return nil
}

// sending counts texts to the test's number still being sent.
func (h *harness) sending() int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FROM messages m
		JOIN users u ON u.id = m.user_id
		WHERE u.phone = $1 AND m.direction = 'outbound' AND m.status = 'sending'`, h.phone).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// waiting counts texts from the test's number still waiting for a reply.
func (h *harness) waiting() int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FROM messages m
		JOIN users u ON u.id = m.user_id
		WHERE u.phone = $1 AND m.direction = 'inbound' AND m.status = 'received'`, h.phone).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestWebhookConversation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	inID := fmt.Sprintf("server-in-%d", uniq())

	if code := h.text(inID, "hi"); code != http.StatusOK {
		t.Fatalf("first webhook: %d", code)
	}
	if code := h.text(inID, "hi"); code != http.StatusOK {
		t.Fatalf("retried webhook: %d", code)
	}
	time.Sleep(200 * time.Millisecond)
	if s := h.waitSends(1); len(s) != 1 {
		t.Fatalf("retried webhook caused another reply: %v", s)
	}

	var outID string
	if err := h.pool.QueryRow(ctx, `SELECT m.provider_id FROM messages m JOIN users u ON u.id = m.user_id
		WHERE u.phone = $1 AND m.direction = 'outbound'`, h.phone).Scan(&outID); err != nil {
		t.Fatal(err)
	}
	if code := h.post(map[string]any{"event_type": "message.finalized", "payload": map[string]any{
		"id": outID, "parts": 1, "to": []any{map[string]any{"status": "delivered"}},
		"cost": map[string]any{"amount": "0.0098", "currency": "USD"},
	}}); code != http.StatusOK {
		t.Fatalf("delivery report: %d", code)
	}

	// A first text gets the intro without an LLM call; the second text's
	// request carries that exchange as history, and its reply asks the first
	// setup question.
	h.text(inID+"-2", "and again")
	if s := h.waitSends(2); s[0] != agent.Intro() || s[1] != "reply 1 What should I call you?" {
		t.Errorf("sent = %q", s)
	}
	h.fakes.mu.Lock()
	last := h.fakes.requests[len(h.fakes.requests)-1]
	h.fakes.mu.Unlock()
	if want := "Saturday, October 3, 2026, 12:05 PM (America/Toronto)"; !strings.Contains(last[0].Content, want) {
		t.Errorf("system prompt lacks local time %q:\n%s", want, last[0].Content)
	}
	var roles, bodies []string
	for _, m := range last[1:] {
		roles = append(roles, m.Role)
		bodies = append(bodies, m.Content)
	}
	if fmt.Sprint(roles) != "[user assistant user]" || fmt.Sprint(bodies) != fmt.Sprint([]string{"hi", agent.Intro(), "and again"}) {
		t.Errorf("history = %v %v", roles, bodies)
	}

	rows, err := h.pool.Query(ctx, `SELECT m.direction, m.status, m.cost_usd::text FROM messages m
		JOIN users u ON u.id = m.user_id WHERE u.phone = $1 ORDER BY m.id`, h.phone)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var dir, status string
		var cost *string
		if err := rows.Scan(&dir, &status, &cost); err != nil {
			t.Fatal(err)
		}
		c := "-"
		if cost != nil {
			c = *cost
		}
		got = append(got, dir+"/"+status+"/"+c)
	}
	want := "[inbound/answered/0.002500 outbound/delivered/0.009800 inbound/answered/0.002500 outbound/queued/-]"
	if fmt.Sprint(got) != want {
		t.Errorf("messages =\n %v\nwant\n %v", got, want)
	}

	var calls int
	var llmCost string
	if err := h.pool.QueryRow(ctx, `SELECT count(*), sum(c.cost_usd)::text FROM llm_calls c
		JOIN messages m ON m.id = c.message_id JOIN users u ON u.id = m.user_id
		WHERE u.phone = $1`, h.phone).Scan(&calls, &llmCost); err != nil {
		t.Fatal(err)
	}
	// 100 input tokens at $1/M plus 10 output at $2/M, once.
	if calls != 1 || llmCost != "0.00012000" {
		t.Errorf("llm_calls: count=%d cost=%s", calls, llmCost)
	}
}

// TestWaitForReplies checks shutdown can wait for a reply in progress, since
// its text has been acknowledged and Telnyx won't send it again.
func TestWaitForReplies(t *testing.T) {
	h := newHarness(t)
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release() // A held send would keep the fake Telnyx from closing.
	h.fakes.mu.Lock()
	h.fakes.hold = hold
	h.fakes.mu.Unlock()

	if code := h.text(fmt.Sprintf("server-in-%d", uniq()), "hi"); code != http.StatusOK {
		t.Fatalf("webhook: %d", code)
	}
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if h.sms.WaitReplies(short) {
		t.Fatal("wait ended with a reply still sending")
	}

	release()
	long, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !h.sms.WaitReplies(long) {
		t.Fatal("timed out waiting for the reply")
	}
	if s, n := h.fakes.sent(), h.sending(); len(s) != 1 || n != 0 {
		t.Errorf("sent = %q, still sending = %d", s, n)
	}
}

func TestGreetOnce(t *testing.T) {
	h := newHarness(t)
	h.sms.Greet(context.Background())
	if s := h.waitSends(1); s[0] != agent.Intro() {
		t.Errorf("greeting = %q", s[0])
	}
	// A restart does not greet again.
	h.sms.Greet(context.Background())
	time.Sleep(100 * time.Millisecond)
	if s := h.fakes.sent(); len(s) != 1 {
		t.Errorf("greeted twice: %q", s)
	}
}

func TestWebhookRejectsUnsigned(t *testing.T) {
	h := newHarness(t)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/telnyx", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unsigned webhook: %d", rec.Code)
	}
}

// TestGreetNeedsLLM checks nobody is greeted without an LLM, since setup
// can't go on without one.
func TestGreetNeedsLLM(t *testing.T) {
	h := newHarness(t)
	h.sms.Agent.LLM = nil
	h.sms.Greet(context.Background())
	time.Sleep(100 * time.Millisecond)
	if s := h.fakes.sent(); len(s) != 0 {
		t.Errorf("greeted without an LLM: %q", s)
	}
}

// greeted gives the test's number an earlier exchange, so its next text
// goes to the LLM instead of getting the intro.
func (h *harness) greeted() int64 {
	h.t.Helper()
	ctx := context.Background()
	user, err := h.sms.Store.UpsertUser(ctx, h.phone)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO messages (user_id, direction, body, status)
		VALUES ($1, 'inbound', 'hi', 'answered'), ($1, 'outbound', 'hello', 'delivered')`, user.ID); err != nil {
		h.t.Fatal(err)
	}
	return user.ID
}

// waitFor polls until ok or fails after a few seconds.
func (h *harness) waitFor(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

// TestRepliesInOrder checks a user's second text waits for the reply to the
// first, so its history has that reply in it, and each reply records the
// text it answers.
func TestRepliesInOrder(t *testing.T) {
	h := newHarness(t)
	userID := h.greeted()
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	h.fakes.mu.Lock()
	h.fakes.hold = hold
	h.fakes.mu.Unlock()

	h.text(fmt.Sprintf("server-in-%d", uniq()), "first")
	h.waitFor("the first LLM call", func() bool { return h.fakes.llmCalls() == 1 })
	h.text(fmt.Sprintf("server-in-%d", uniq()), "second")
	time.Sleep(200 * time.Millisecond)
	if n := h.fakes.llmCalls(); n != 1 {
		t.Errorf("LLM calls while the first reply is sending = %d, want 1", n)
	}
	release()
	sent := h.waitSends(2)
	h.fakes.mu.Lock()
	second := h.fakes.requests[1]
	h.fakes.mu.Unlock()
	var got []string
	for _, m := range second[1:] {
		got = append(got, m.Role+":"+m.Content)
	}
	if want := fmt.Sprint([]string{"user:hi", "assistant:hello", "user:first", "assistant:" + sent[0], "user:second"}); fmt.Sprint(got) != want {
		t.Errorf("second history = %v, want %s", got, want)
	}
	rows, err := h.pool.Query(context.Background(), `SELECT o.body, i.body FROM messages o JOIN messages i ON i.id = o.reply_to
		WHERE o.user_id = $1 ORDER BY o.id`, userID)
	if err != nil {
		t.Fatal(err)
	}
	var pairs []string
	for rows.Next() {
		var out, in string
		if err := rows.Scan(&out, &in); err != nil {
			t.Fatal(err)
		}
		pairs = append(pairs, in+" -> "+strings.Fields(out)[0]+" "+strings.Fields(out)[1])
	}
	if fmt.Sprint(pairs) != "[first -> reply 1 second -> reply 2]" {
		t.Errorf("replies = %v", pairs)
	}
}

// TestUndoWaits checks "undo" sent while the text before it is still with
// the LLM waits for that text's change and reverses it, instead of the one
// before, while another number's text isn't held up.
func TestUndoWaits(t *testing.T) {
	h := newHarness(t)
	userID := h.greeted()
	other := fmt.Sprintf("+1888%07d", uniq()%10_000_000)
	h.sms.AllowedSenders = append(h.sms.AllowedSenders, other)
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	h.fakes.mu.Lock()
	h.fakes.llmHold = hold
	h.fakes.answers = []string{
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_0","type":"function","function":{"name":"log_intake",` +
			`"arguments":"{\"calories\":600,\"protein\":null,\"carbs\":null,\"fat\":null,\"water\":null,\"water_unit\":null,\"date\":null}"}}]}`,
		`{"role":"assistant","content":"Logged 600 cal."}`,
	}
	h.fakes.mu.Unlock()

	h.text(fmt.Sprintf("server-in-%d", uniq()), "ate 600 cal")
	h.waitFor("the first LLM call", func() bool { return h.fakes.llmCalls() == 1 })
	h.text(fmt.Sprintf("server-in-%d", uniq()), "undo")
	// Another number's text reaches the LLM while this number's wait.
	h.textFrom(other, fmt.Sprintf("server-in-%d", uniq()), "hi")
	h.textFrom(other, fmt.Sprintf("server-in-%d", uniq()), "hello?")
	h.waitFor("the other number's LLM call", func() bool { return h.fakes.llmCalls() == 2 })
	time.Sleep(200 * time.Millisecond)
	if s := h.fakes.sent(); len(s) != 1 || s[0] != agent.Intro() {
		t.Errorf("sent while the LLM is held = %q, want only the other number's intro", s)
	}
	release()
	sent := h.waitSends(4)
	var mine []string
	for _, s := range sent {
		if strings.HasPrefix(s, "Logged") || strings.HasPrefix(s, "Undid") || strings.HasPrefix(s, "Nothing") {
			mine = append(mine, s)
		}
	}
	if len(mine) != 2 || !strings.HasPrefix(mine[0], "Logged 600 cal.") || !strings.HasPrefix(mine[1], "Undid") {
		t.Errorf("replies = %q", mine)
	}
	var live, all int
	if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE deleted_at IS NULL), count(*) FROM intake_logs
		WHERE user_id = $1`, userID).Scan(&live, &all); err != nil {
		t.Fatal(err)
	}
	if live != 0 || all != 1 {
		t.Errorf("intake rows live %d of %d, want 0 of 1", live, all)
	}
}
