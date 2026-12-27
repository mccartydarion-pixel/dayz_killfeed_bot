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

// Phase 2.3, section 6: two real browser pages buy through the website's production build.
//
// The layers, all on this machine: Chromium (Playwright, two pages in one context, one synthetic
// buyer) -> the driver's proxy (the barriers on requests and answers) -> `next start` of a website
// checkout, with its real pages, server actions, cookies and HTTP client -> this bot's real routes
// on a loopback listener -> the disposable PostgreSQL. Not real: Discord, the billing provider and
// the sign-in (a session made with the run's own made-up secret). The website side is
// lib/saas/testing/browserCheckout.mts of the website repository.
//
// It is a local harness. It runs when P23_BROWSER_CHECKOUT=1 and P21_WEBSITE_DIR names a website
// checkout with installed dependencies and a finished `npm run build`; otherwise it is skipped and
// says so. Playwright's Chromium must be installed, or PLAYWRIGHT_CHROMIUM name another binary.

type p23BrowserResult struct {
	Browser            string   `json:"browser"`
	BothWaiting        bool     `json:"bothWaiting"`
	SecondStillWaiting bool     `json:"secondStillWaiting"`
	FirstOrder         int64    `json:"firstOrder"`
	SecondOrder        int64    `json:"secondOrder"`
	AgainOrder         int64    `json:"againOrder"`
	CleanForm          bool     `json:"cleanForm"`
	Promised           bool     `json:"promised"`
	PendingAfterReload bool     `json:"pendingAfterReload"`
	NewOrderOffered    bool     `json:"newOrderOffered"`
	StaleNamesOrder    bool     `json:"staleNamesOrder"`
	OrderCookiesAtEnd  int      `json:"orderCookiesAtEnd"`
	Problems           []string `json:"problems"`
}

// p23Checkpoint is the database, and the purchases the bot had received, at a named point.
type p23Checkpoint struct {
	p22Checkpoint
	posts, keys int
}

func p23FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func p23RunBrowser(t *testing.T, f *f5World, schedule string) (p23BrowserResult, map[string]p23Checkpoint) {
	t.Helper()
	site := os.Getenv("P21_WEBSITE_DIR")
	for _, needed := range []string{filepath.Join("node_modules", "tsx", "dist", "cli.mjs"), filepath.Join("node_modules", "next", "dist", "bin", "next"), filepath.Join(".next", "BUILD_ID")} {
		if _, err := os.Stat(filepath.Join(site, needed)); err != nil {
			t.Fatalf("the website checkout at P21_WEBSITE_DIR is not installed and built: %v", err)
		}
	}
	// The site reads these files by itself: a checkout that has one could name a real service.
	for _, name := range []string{".env", ".env.local", ".env.production", ".env.production.local"} {
		if _, err := os.Stat(filepath.Join(site, name)); err == nil {
			t.Fatalf("the website checkout has a %s file; this test only runs without one", name)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	f.a.HTTPServer.Handle("POST /api/saas/users/sync", f.a.handleUserSync)
	f.a.HTTPServer.Handle("GET /api/saas/organizations", f.a.handleListOrganizations)
	barrier := f.holdProduct()

	var mu sync.Mutex
	posts, keys := 0, map[string]bool{}
	upstream, _ := url.Parse(f.base)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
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
	bot := listen(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/shop/purchases") {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var sent struct {
				Key string `json:"idempotencyKey"`
			}
			_ = json.Unmarshal(body, &sent)
			mu.Lock()
			posts++
			keys[sent.Key] = true
			mu.Unlock()
		}
		proxy.ServeHTTP(w, r)
	}))
	checkpoints := map[string]p23Checkpoint{}
	control := http.NewServeMux()
	control.HandleFunc("/held", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.ParseInt(r.URL.Query().Get("n"), 10, 64)
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if barrier.waiting() == n {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		http.Error(w, fmt.Sprintf("%d purchases in flight, want %d", barrier.waiting(), n), http.StatusGatewayTimeout)
	})
	control.HandleFunc("/release", func(http.ResponseWriter, *http.Request) { barrier.release() })
	control.HandleFunc("/checkpoint", func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		checkpoints[r.URL.Query().Get("name")] = p23Checkpoint{p22Checkpoint{state: f.state(), ledger: f.ledger()}, posts, len(keys)}
	})
	controlURL := listen(control)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	sitePort, proxyPort := p23FreePort(t), p23FreePort(t)
	const secret = "p23-made-up-session-secret"
	// A clean environment: nothing inherited that names a real service or database.
	base := []string{"PATH=" + os.Getenv("PATH"), "SystemRoot=" + os.Getenv("SystemRoot"), "TEMP=" + os.Getenv("TEMP"), "TMP=" + os.Getenv("TMP"), "SESSION_SECRET=" + secret}
	fence := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Join(site, "lib", "saas", "testing", "loopbackFence.mjs")), "/")}
	next := exec.CommandContext(ctx, node, "--import", fence.String(), filepath.Join(site, "node_modules", "next", "dist", "bin", "next"), "start", "-H", "127.0.0.1", "-p", fmt.Sprint(sitePort))
	next.Dir = site
	next.Env = append(append([]string{}, base...), "NODE_ENV=production", "NEXT_TELEMETRY_DISABLED=1",
		"CHAMPION_SAAS_DATA_MODE=api", "CHAMPION_SAAS_API_URL="+bot, "CHAMPION_SAAS_API_SECRET=test-secret",
		"DISCORD_CLIENT_ID=1", "DISCORD_CLIENT_SECRET=x", fmt.Sprintf("AUTH_URL=http://localhost:%d", proxyPort), "AUTH_TRUST_HOST=true")
	var siteLog bytes.Buffer
	next.Stdout, next.Stderr = &siteLog, &siteLog
	if err := next.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			_ = next.Process.Kill() // this test's own child, by its handle
			_ = next.Wait()
		}
	}
	defer stop()
	up := false
	for deadline := time.Now().Add(60 * time.Second); !up && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", sitePort), 200*time.Millisecond); err == nil {
			_ = c.Close()
			up = true
		}
	}
	if !up {
		stop()
		t.Fatalf("the website did not start:\n%s", siteLog.String())
	}

	cmd := exec.CommandContext(ctx, node, filepath.Join(site, "node_modules", "tsx", "dist", "cli.mjs"), filepath.Join(site, "lib", "saas", "testing", "browserCheckout.mts"))
	cmd.Dir = site
	cmd.Env = append(append([]string{}, base...), "NODE_ENV=test", "P21_CONTROL_URL="+controlURL, "P21_ACTOR="+f.player, fmt.Sprintf("P21_PRODUCT=%d", f.item),
		fmt.Sprintf("P23_SITE_PORT=%d", sitePort), fmt.Sprintf("P23_PROXY_PORT=%d", proxyPort), "P23_SCHEDULE="+schedule,
		// Where Playwright keeps its browsers.
		"LOCALAPPDATA="+os.Getenv("LOCALAPPDATA"), "USERPROFILE="+os.Getenv("USERPROFILE"), "HOME="+os.Getenv("HOME"), "PLAYWRIGHT_CHROMIUM="+os.Getenv("PLAYWRIGHT_CHROMIUM"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	barrier.release()
	stop()
	line := ""
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "P23_RESULT ") {
			line = strings.TrimSpace(strings.TrimPrefix(l, "P23_RESULT "))
		}
	}
	if err != nil || line == "" {
		t.Fatalf("the browser checkout did not finish: %v\nstdout:\n%s\nstderr:\n%s\nsite:\n%s", err, out, stderr.String(), siteLog.String())
	}
	if strings.Contains(siteLog.String(), "P23_FENCE") {
		t.Errorf("the website tried to reach another machine:\n%s", siteLog.String())
	}
	var got p23BrowserResult
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("result: %v: %s", err, line)
	}
	t.Logf("BROWSER %s", line)
	for _, p := range got.Problems {
		t.Errorf("the page reported an error: %s", p)
	}
	return got, checkpoints
}

func TestP23BrowserTwoPagesOneBuyer(t *testing.T) {
	if os.Getenv("P23_BROWSER_CHECKOUT") != "1" || os.Getenv("P21_WEBSITE_DIR") == "" {
		t.Skip("P23_BROWSER_CHECKOUT=1 and P21_WEBSITE_DIR (an installed and built website checkout) are not both set: no browser is run here (local harness, see the file comment)")
	}
	for _, schedule := range []string{"overlap-a-first", "overlap-b-first", "lost-answer"} {
		t.Run(schedule, func(t *testing.T) {
			f := newF5World(t, newFactionWorld(t))
			opening, openingState := f.ledger(), f.state()
			got, at := p23RunBrowser(t, f, schedule)
			// The database at a checkpoint is exactly want orders with everything one order entails.
			// posts is how many purchase requests the bot had received, under want keys.
			expect := func(name string, want int64, posts int) {
				t.Helper()
				c, ok := at[name]
				if !ok {
					t.Fatalf("the browser did not reach the checkpoint %q", name)
				}
				orders, debitRows, debited, stock, deliveries := f.p22Delta(schedule+", "+name, opening, openingState, c.ledger, c.state)
				if orders != want || debitRows != want || debited != want*f5Price || stock != want || deliveries != want || c.state.Items-openingState.Items != want {
					t.Errorf("%s: want %d orders, each with one debit of %d, one unit of stock and one delivery owed; got %d orders, %d debit rows (%d points), %d units, %d deliveries", name, want, f5Price, orders, debitRows, debited, stock, deliveries)
				}
				if c.posts != posts {
					t.Errorf("%s: the bot received %d purchase requests, want %d", name, c.posts, posts)
				}
				if keys := max(int(want), 1); c.keys != keys {
					t.Errorf("%s: the purchases came under %d keys, want %d", name, c.keys, keys)
				}
			}
			if schedule == "lost-answer" {
				expect("inflight", 0, 1)
				expect("one", 1, 1)
				expect("stale", 1, 1)
				expect("again", 2, 2)
				if got.Promised || !got.PendingAfterReload || got.NewOrderOffered {
					t.Errorf("a page whose answer was lost must say it does not know, keep the order over a reload and offer no new one: %+v", got)
				}
				if !got.StaleNamesOrder {
					t.Errorf("the stale confirmation was not told about order %d", got.FirstOrder)
				}
			} else {
				expect("one", 1, 2)
				expect("again", 2, 3)
				if !got.BothWaiting || !got.SecondStillWaiting {
					t.Errorf("the overlap or the order of the answers was not produced: %+v", got)
				}
				if got.FirstOrder != got.SecondOrder {
					t.Errorf("the two pages show two receipts: %d and %d", got.FirstOrder, got.SecondOrder)
				}
			}
			// The receipts on the pages are the orders in the database.
			var firstID, lastID int64
			if err := f.a.DB.Pool.QueryRow(context.Background(), `SELECT MIN(id), MAX(id) FROM shop_purchases WHERE installation_id=$1`, f.a1.InstallationID).Scan(&firstID, &lastID); err != nil {
				t.Fatal(err)
			}
			if got.FirstOrder != firstID || got.AgainOrder != lastID || firstID == lastID {
				t.Errorf("the pages show orders %d and %d, the database has %d and %d", got.FirstOrder, got.AgainOrder, firstID, lastID)
			}
			if !got.CleanForm || got.OrderCookiesAtEnd != 0 {
				t.Errorf("an order is still held open after settlement: %+v", got)
			}
			f.reconcile("browser, "+schedule, opening, openingState, 2)
		})
	}
}
