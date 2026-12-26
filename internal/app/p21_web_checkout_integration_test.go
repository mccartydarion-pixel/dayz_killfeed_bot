//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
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

// Phase 2.1, section 6: the delayed commit through the website's real checkout.
//
// This test runs the bot's real routes on a loopback listener over the disposable database (the
// world of the other shop tests: fake Discord, fake billing provider) and starts the website's own
// checkout code against it: lib/saas/testing/loopbackCheckout.ts in the website repository, which
// runs the real checkout sequence, server actions, open-order cookie and signed HTTP client, with
// only Next's session and cookie plumbing replaced. Its `fetch` is fenced to 127.0.0.1.
//
// It needs a checkout of the website with its dependencies installed, so it runs only when
// P21_WEBSITE_DIR names one (and P21_WEBSITE_SCRIPT, optionally, another driver script). It is a
// local harness: in CI, where that directory is not given, it is skipped and says so.
//
// Between the website and the bot stands a small proxy, as a hosting edge does. On request it
// drops the buyer-side connection of one purchase while the request to the bot goes on: the
// "answer lost while the bot is still working" that a plain timeout cannot produce (a bot that
// sees its caller hang up stops the transaction; see TestP21DelayedCommitAbandonedConnectionWhileInFlight).

type p21Edge struct {
	t        *testing.T
	upstream *url.URL
	proxy    *httputil.ReverseProxy
	mu       sync.Mutex
	loseNext bool
	lost     chan int // the bot's own status for the purchase whose answer was dropped
}

func (e *p21Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	lose := e.loseNext && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/shop/purchases")
	if lose {
		e.loseNext = false
	}
	e.mu.Unlock()
	if !lose {
		e.proxy.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	req, err := http.NewRequestWithContext(context.Background(), r.Method, e.upstream.String()+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		e.t.Errorf("edge: %v", err)
		return
	}
	req.Header = r.Header.Clone()
	go func() {
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			e.lost <- 0
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		e.lost <- resp.StatusCode
	}()
	// The buyer's side of the connection goes away; the bot's side stays.
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
		}
	}
}

func TestP21WebActionDelayedCommitIsOneOrderOneDebit(t *testing.T) {
	site := os.Getenv("P21_WEBSITE_DIR")
	if site == "" {
		t.Skip("P21_WEBSITE_DIR is not set: the website's checkout is not run against this bot here (local harness, see the file comment)")
	}
	script := os.Getenv("P21_WEBSITE_SCRIPT")
	if script == "" {
		script = filepath.Join("lib", "saas", "testing", "loopbackCheckout.ts")
	}
	tsx := filepath.Join(site, "node_modules", "tsx", "dist", "cli.mjs")
	if _, err := os.Stat(tsx); err != nil {
		t.Fatalf("the website checkout at P21_WEBSITE_DIR has no installed dependencies (%v)", err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node: %v", err)
	}

	f := newF5World(t, newFactionWorld(t))
	// The website signs its user in and asks for their organizations before anything else; the
	// world of the shop tests does not serve those two routes, so the real handlers are added here.
	f.a.HTTPServer.Handle("POST /api/saas/users/sync", f.a.handleUserSync)
	f.a.HTTPServer.Handle("GET /api/saas/organizations", f.a.handleListOrganizations)
	opening, openingState := f.ledger(), f.state()
	barrier := f.holdProduct()

	upstream, _ := url.Parse(f.base)
	edge := &p21Edge{t: t, upstream: upstream, proxy: httputil.NewSingleHostReverseProxy(upstream), lost: make(chan int, 1)}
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
	control := http.NewServeMux()
	control.HandleFunc("/lose-next", func(w http.ResponseWriter, _ *http.Request) {
		edge.mu.Lock()
		edge.loseNext = true
		edge.mu.Unlock()
	})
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

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, tsx, script)
	cmd.Dir = site
	// A clean environment: nothing inherited that names a real service or database.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "SystemRoot=" + os.Getenv("SystemRoot"), "TEMP=" + os.Getenv("TEMP"), "TMP=" + os.Getenv("TMP"),
		"NODE_ENV=test", "P21_BOT_URL=" + listen(edge), "P21_CONTROL_URL=" + listen(control),
		"P21_ACTOR=" + f.player, fmt.Sprintf("P21_INSTALLATION=%d", f.a1.InstallationID), fmt.Sprintf("P21_PRODUCT=%d", f.item),
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	barrier.release()
	var line string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "P21_RESULT ") {
			line = strings.TrimSpace(strings.TrimPrefix(l, "P21_RESULT "))
		}
	}
	if err != nil || line == "" {
		t.Fatalf("the website checkout did not finish: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr.String())
	}
	t.Logf("WEBSITE %s", line)
	var got struct {
		Lost, Final, After struct {
			Kind    string  `json:"kind"`
			Message *string `json:"message"`
		}
		PurchaseID *int64 `json:"purchaseId"`
		Posts      int    `json:"posts"`
		Keys       int    `json:"keys"`
		OpenAtEnd  int    `json:"openAtEnd"`
	}
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("result: %v: %s", err, line)
	}

	// The bot's own answer to the request whose answer the buyer never saw: it was accepted.
	select {
	case status := <-edge.lost:
		if status != http.StatusCreated {
			t.Errorf("the request whose answer was lost was answered %d by the bot, want 201", status)
		}
	case <-time.After(15 * time.Second):
		t.Error("the request whose answer was lost never finished on the bot")
	}
	var problems []string
	if got.Lost.Kind != "uncertain" {
		problems = append(problems, fmt.Sprintf("after the lost answer and the empty look the page said %q, want the order pending (uncertain)", got.Lost.Kind))
	}
	if got.Lost.Message != nil && (strings.Contains(strings.ToLower(*got.Lost.Message), "no points were taken") || strings.Contains(strings.ToLower(*got.Lost.Message), "nothing was bought")) {
		problems = append(problems, "the page promised that no points were taken while the order was in flight")
	}
	if got.Keys != 1 {
		problems = append(problems, fmt.Sprintf("the purchases were sent under %d idempotency keys, want 1", got.Keys))
	}
	if got.Final.Kind != "confirmed" && got.Final.Kind != "recovered" {
		problems = append(problems, fmt.Sprintf("the final step is %q, want the one order", got.Final.Kind))
	}
	state, closing := f.state(), f.ledger()
	orders := state.Purchases - openingState.Purchases
	t.Logf("LEDGER website checkout against the loopback bot: opening %d - shop debits %d = %d; closing %d; orders %d; shop debit rows %d; stock %d -> %d",
		opening.Balance, closing.ShopDebits-opening.ShopDebits, opening.Balance-(closing.ShopDebits-opening.ShopDebits), closing.Balance, orders, closing.ShopDebitRows-opening.ShopDebitRows, openingState.Stock, state.Stock)
	if orders != 1 || closing.ShopDebitRows-opening.ShopDebitRows != 1 || closing.Balance != opening.Balance-f5Price {
		problems = append(problems, fmt.Sprintf("%d orders and %d points debited for one confirmed order (price %d)", orders, opening.Balance-closing.Balance, f5Price))
	}
	if len(problems) != 0 {
		t.Fatalf("the website checkout against this bot:\n - %s", strings.Join(problems, "\n - "))
	}
	// The receipt the buyer ends with is the one order in the database.
	var id int64
	if err := f.a.DB.Pool.QueryRow(context.Background(), `SELECT id FROM shop_purchases WHERE installation_id=$1 ORDER BY id DESC LIMIT 1`, f.a1.InstallationID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if got.PurchaseID == nil || *got.PurchaseID != id {
		t.Fatalf("the buyer's receipt names order %v, the database has %d", got.PurchaseID, id)
	}
	if got.OpenAtEnd != 0 {
		t.Fatalf("%d open orders are still kept by the page after settlement", got.OpenAtEnd)
	}
	f.reconcile("website checkout against the loopback bot", opening, openingState, 1)
}
