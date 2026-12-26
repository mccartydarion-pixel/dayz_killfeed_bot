//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Phase 2.2, section 1: two tabs confirm one order, through the website's real checkout.
//
// The bot's real routes run on a loopback listener over the disposable database, as in
// p21_web_checkout_integration_test.go. The website side is lib/saas/testing/loopbackOverlap.ts of
// the website repository: two browser tabs of one buyer, each server action its own request with
// the cookies the browser held when it left, the real checkout sequence, actions and HTTP client.
//
// The schedule is forced by three barriers, none of them a sleep:
//   - the website driver decides when each "open the order" response reaches the browser;
//   - the product's row lock (p21Barrier) holds the purchase transactions in flight;
//   - the edge between website and bot withholds each purchase's answer until asked for it, so
//     the answers can be delivered in either order.
//
// Schedules: both purchases in flight together with the first tab answered first, the same with
// the second tab answered first, and the first order committed and answered before the second
// tab's (stale) confirmation leaves, followed by a deliberate second confirmation.
//
// It needs a website checkout with installed dependencies: P21_WEBSITE_DIR (P22_SITE_DIR, when
// set, is the checkout whose code is driven while the driver script is taken from
// P21_WEBSITE_DIR; this is how an untouched earlier website revision is measured). Without
// P21_WEBSITE_DIR it is skipped and says so.

// p22Edge stands between website and bot. With hold on, the answer to each purchase is kept back
// until the control endpoint asks for it by its arrival number.
type p22Edge struct {
	proxy   *httputil.ReverseProxy
	mu      sync.Mutex
	hold    bool
	arrived int
	gates   map[int]chan struct{}
	done    map[int]chan struct{}
}

func (e *p22Edge) gate(m map[int]chan struct{}, n int) chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m[n] == nil {
		m[n] = make(chan struct{})
	}
	return m[n]
}

func (e *p22Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	held := e.hold && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/shop/purchases")
	n := 0
	if held {
		e.arrived++
		n = e.arrived
	}
	e.mu.Unlock()
	if !held {
		e.proxy.ServeHTTP(w, r)
		return
	}
	rec := httptest.NewRecorder()
	// The bot keeps working on the request whatever becomes of the buyer's side.
	e.proxy.ServeHTTP(rec, r.WithContext(context.WithoutCancel(r.Context())))
	close(e.gate(e.done, n))
	<-e.gate(e.gates, n)
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

type p22Step struct {
	Kind      string  `json:"kind"`
	Message   *string `json:"message"`
	Order     *int64  `json:"order"`
	Duplicate *bool   `json:"duplicate"`
}

type p22Result struct {
	Schedule      string   `json:"schedule"`
	TabA          *p22Step `json:"tabA"`
	TabB          *p22Step `json:"tabB"`
	First         *p22Step `json:"first"`
	Stale         *p22Step `json:"stale"`
	Again         *p22Step `json:"again"`
	SecondSend    bool     `json:"secondSend"`
	Posts         int      `json:"posts"`
	Keys          int      `json:"keys"`
	RestoredAtEnd bool     `json:"restoredAtEnd"`
}

// p22Checkpoint is the database as it stood when the website driver reached a named point.
type p22Checkpoint struct {
	state  f5State
	ledger p21Ledger
}

func p22RunSite(t *testing.T, f *f5World, schedule string) (p22Result, map[string]p22Checkpoint, *p21Barrier) {
	t.Helper()
	site := os.Getenv("P21_WEBSITE_DIR")
	tsx := filepath.Join(site, "node_modules", "tsx", "dist", "cli.mjs")
	if _, err := os.Stat(tsx); err != nil {
		t.Fatalf("the website checkout at P21_WEBSITE_DIR has no installed dependencies (%v)", err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	script := filepath.Join(site, "lib", "saas", "testing", "loopbackOverlap.ts")
	driven := os.Getenv("P22_SITE_DIR")
	if driven == "" {
		driven = site
	}
	f.a.HTTPServer.Handle("POST /api/saas/users/sync", f.a.handleUserSync)
	f.a.HTTPServer.Handle("GET /api/saas/organizations", f.a.handleListOrganizations)

	var barrier *p21Barrier
	if schedule != "committed-first" {
		barrier = f.holdProduct()
	}
	upstream, _ := url.Parse(f.base)
	edge := &p22Edge{proxy: httputil.NewSingleHostReverseProxy(upstream), gates: map[int]chan struct{}{}, done: map[int]chan struct{}{}}
	listen := func(h http.Handler) string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: h}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })
		return "http://" + ln.Addr().String()
	}
	var mu sync.Mutex
	checkpoints := map[string]p22Checkpoint{}
	control := http.NewServeMux()
	control.HandleFunc("/hold-answers", func(http.ResponseWriter, *http.Request) {
		edge.mu.Lock()
		edge.hold = true
		edge.mu.Unlock()
	})
	control.HandleFunc("/waiting", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, barrier.waiting()) })
	control.HandleFunc("/held", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.ParseInt(r.URL.Query().Get("n"), 10, 64)
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			if barrier.waiting() == n {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		http.Error(w, fmt.Sprintf("%d purchases in flight, want %d", barrier.waiting(), n), http.StatusGatewayTimeout)
	})
	control.HandleFunc("/release", func(http.ResponseWriter, *http.Request) { barrier.release() })
	control.HandleFunc("/answer", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		select {
		case <-edge.gate(edge.done, n): // the bot has decided this purchase
			close(edge.gate(edge.gates, n))
		case <-time.After(20 * time.Second):
			http.Error(w, fmt.Sprintf("purchase %d was never answered by the bot", n), http.StatusGatewayTimeout)
		}
	})
	control.HandleFunc("/checkpoint", func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		checkpoints[r.URL.Query().Get("name")] = p22Checkpoint{state: f.state(), ledger: f.ledger()}
		mu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, tsx, script)
	cmd.Dir = driven
	// A clean environment: nothing inherited that names a real service or database.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "SystemRoot=" + os.Getenv("SystemRoot"), "TEMP=" + os.Getenv("TEMP"), "TMP=" + os.Getenv("TMP"),
		"NODE_ENV=test", "P21_BOT_URL=" + listen(edge), "P21_CONTROL_URL=" + listen(control),
		"P21_ACTOR=" + f.player, fmt.Sprintf("P21_INSTALLATION=%d", f.a1.InstallationID), fmt.Sprintf("P21_PRODUCT=%d", f.item),
		"P22_SCHEDULE=" + schedule, "P22_SITE_DIR=" + driven,
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if barrier != nil {
		barrier.release()
	}
	var line string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "P22_RESULT ") {
			line = strings.TrimSpace(strings.TrimPrefix(l, "P22_RESULT "))
		}
	}
	if err != nil || line == "" {
		t.Fatalf("the website checkout did not finish: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr.String())
	}
	var got p22Result
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("result: %v: %s", err, line)
	}
	// Keys are random and say nothing; the rest of the line is the observation.
	t.Logf("WEBSITE %s", line)
	return got, checkpoints, barrier
}

// p22Delta logs and returns what one stretch of the test did to the buyer's account and the shop.
func (f *f5World) p22Delta(what string, opening p21Ledger, openingState f5State, closing p21Ledger, state f5State) (orders, debitRows, debited, stock, deliveries int64) {
	f.t.Helper()
	orders, debitRows, debited = state.Purchases-openingState.Purchases, closing.ShopDebitRows-opening.ShopDebitRows, closing.ShopDebits-opening.ShopDebits
	stock, deliveries = openingState.Stock-state.Stock, state.Deliveries-openingState.Deliveries
	credits, debits := closing.Credits-opening.Credits, closing.Debits-opening.Debits
	f.t.Logf("LEDGER %s (real disposable database): opening %d + credits %d - debits %d = %d; closing %d; orders %d; shop debit rows %d (%d points); stock taken %d (%d -> %d); deliveries owed %d; item lines %d",
		what, opening.Balance, credits, debits, opening.Balance+credits-debits, closing.Balance, orders, debitRows, debited, stock, openingState.Stock, state.Stock, deliveries, state.Items-openingState.Items)
	if opening.Balance+credits-debits != closing.Balance {
		f.t.Errorf("%s: opening %d + credits %d - debits %d != closing %d", what, opening.Balance, credits, debits, closing.Balance)
	}
	return
}

func p22NeedSite(t *testing.T) {
	t.Helper()
	if os.Getenv("P21_WEBSITE_DIR") == "" {
		t.Skip("P21_WEBSITE_DIR is not set: the website's checkout is not run against this bot here (local harness, see the file comment)")
	}
}

// Both tabs confirm the same order while the browser holds no open order; both purchases are in
// flight together; the answers come back in either order. One confirmed order is one order.
func TestP22WebTwoTabsOverlapIsOneOrderOneDebit(t *testing.T) {
	p22NeedSite(t)
	for _, schedule := range []string{"in-flight-a-first", "in-flight-b-first"} {
		t.Run(schedule, func(t *testing.T) {
			f := newF5World(t, newFactionWorld(t))
			opening, openingState := f.ledger(), f.state()
			got, _, _ := p22RunSite(t, f, schedule)
			orders, debitRows, debited, stock, deliveries := f.p22Delta("two tabs, "+schedule, opening, openingState, f.ledger(), f.state())
			var problems []string
			if got.Keys != 1 {
				problems = append(problems, fmt.Sprintf("the purchases were sent under %d idempotency keys, want 1", got.Keys))
			}
			if orders != 1 || debitRows != 1 || debited != f5Price || stock != 1 || deliveries != 1 {
				problems = append(problems, fmt.Sprintf("one confirmed order became %d orders, %d debit rows (%d points, price %d), %d units of stock, %d deliveries owed", orders, debitRows, debited, f5Price, stock, deliveries))
			}
			for name, step := range map[string]*p22Step{"the first tab": got.TabA, "the second tab": got.TabB} {
				if step == nil || (step.Kind != "confirmed" && step.Kind != "recovered") {
					problems = append(problems, fmt.Sprintf("%s did not end on the order: %+v", name, step))
				}
			}
			if got.TabA != nil && got.TabB != nil && got.TabA.Order != nil && got.TabB.Order != nil && *got.TabA.Order != *got.TabB.Order {
				problems = append(problems, fmt.Sprintf("the tabs hold two different receipts (%d and %d)", *got.TabA.Order, *got.TabB.Order))
			}
			if got.RestoredAtEnd {
				problems = append(problems, "a page loaded after settlement still shows an open order")
			}
			if len(problems) != 0 {
				t.Fatalf("two tabs confirming one order (%s):\n - %s", schedule, strings.Join(problems, "\n - "))
			}
			f.reconcile("two tabs, "+schedule, opening, openingState, 1)
		})
	}
}

// The first tab's order is committed and answered before the second tab's confirmation leaves.
// The second tab still shows the form from before that order existed: its confirmation is stale
// and must not buy by itself. Told about the existing order, a deliberate second confirmation is
// a second, independent purchase.
func TestP22WebStaleConfirmationIsNotASecondOrderAndADeliberateOneIs(t *testing.T) {
	p22NeedSite(t)
	f := newF5World(t, newFactionWorld(t))
	opening, openingState := f.ledger(), f.state()
	got, at, _ := p22RunSite(t, f, "committed-first")
	first, okFirst := at["first"]
	stale, okStale := at["stale"]
	if !okFirst || !okStale || got.First == nil || got.Stale == nil {
		t.Fatalf("the driver did not reach its checkpoints: %+v", got)
	}
	f.p22Delta("the first tab's order", opening, openingState, first.ledger, first.state)
	orders, debitRows, debited, stock, deliveries := f.p22Delta("after the second tab's stale confirmation", opening, openingState, stale.ledger, stale.state)
	var problems []string
	if got.First.Kind != "confirmed" {
		problems = append(problems, fmt.Sprintf("the first tab's order ended %q", got.First.Kind))
	}
	if orders != 1 || debitRows != 1 || debited != f5Price || stock != 1 || deliveries != 1 {
		problems = append(problems, fmt.Sprintf("the stale confirmation bought by itself: %d orders, %d debit rows (%d points), %d units of stock, %d deliveries owed", orders, debitRows, debited, stock, deliveries))
	}
	if got.Stale.Kind != "refused" {
		problems = append(problems, fmt.Sprintf("the stale confirmation ended %q, want it told about the existing order", got.Stale.Kind))
	} else if got.First.Order == nil || got.Stale.Message == nil || !strings.Contains(*got.Stale.Message, fmt.Sprintf("#%d", *got.First.Order)) {
		problems = append(problems, "the stale confirmation was not shown the order that exists")
	}
	if len(problems) != 0 {
		t.Fatalf("a stale second confirmation:\n - %s", strings.Join(problems, "\n - "))
	}
	again, ok := at["again"]
	if !ok || got.Again == nil {
		t.Fatal("the deliberate second confirmation was not made")
	}
	orders, debitRows, debited, stock, deliveries = f.p22Delta("after the deliberate second purchase", opening, openingState, again.ledger, again.state)
	if got.Again.Kind != "confirmed" || got.Again.Order == nil || *got.Again.Order == *got.First.Order || orders != 2 || debitRows != 2 || debited != 2*f5Price || stock != 2 || deliveries != 2 || got.Keys != 2 {
		t.Fatalf("a deliberate second purchase must be a second independent receipt: step %+v, %d orders, %d debit rows (%d points), %d units of stock, %d deliveries owed, %d keys", got.Again, orders, debitRows, debited, stock, deliveries, got.Keys)
	}
	f.reconcile("stale confirmation, then a deliberate second purchase", opening, openingState, 2)
}
