package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/abundo/ergotime-server/internal/auth"
	"github.com/abundo/ergotime-server/internal/config"
	"github.com/abundo/ergotime-server/internal/middleware"
	"github.com/abundo/ergotime-server/internal/models"
	"github.com/coder/websocket"
	"github.com/labstack/echo/v4"
)

// TestPG_MonthlyPageInTheBrowser opens the built monthly report, checks that a
// stored overlap is shown as two intervals, moves half an hour without
// changing the month total, and marks the month invoiced.
func TestPG_MonthlyPageInTheBrowser(t *testing.T) {
	chrome, err := exec.LookPath("google-chrome")
	if err != nil {
		t.Skip("google-chrome is not installed")
	}
	dist := webDistDir(t)
	if _, err := os.Stat(filepath.Join(dist, "index.html")); err != nil {
		t.Skip("web/dist is not built")
	}

	fx, reports, sheets := requirePG(t)
	insertStoredOverlaps(t, fx.user, fx.customer, fx.projA)
	body := createBody(fx.projA, "2026-06-15T08:00:00Z", "2026-06-15T10:00:00Z", "alpha-june", "june-move")
	body["lines"] = []map[string]any{
		{"project_id": fx.projA, "comment": "alpha-june"},
		{"project_id": fx.projB, "comment": "beta-june"},
	}
	postCreate(t, reports, fx.user, false, body)

	hash, err := auth.HashPassword("browser-secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := testDB.Model(&models.User{}).Where("_id = ?", fx.user).Update("password", hash).Error; err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Server: config.ServerConfig{Mode: "debug"},
		Auth: config.AuthConfig{
			JWTSecret:      "test-secret-key-for-jwt-which-is-long",
			TokenTTLHours:  2,
			CookieName:     "ergotime_session",
			CookiePath:     "/",
			CookieSameSite: "lax",
		},
	}
	tokens := auth.NewTokenService(cfg)
	authH := &AuthHandler{DB: testDB, Tokens: tokens, Cfg: cfg}
	authMW := middleware.AuthRequired(tokens, cfg, testDB)
	e := echo.New()
	e.GET("/healthz", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok", "protocol": "3", "version": "test"})
	})
	api := e.Group("/api")
	api.POST("/auth/login", authH.Login)
	api.POST("/auth/logout", authH.Logout)
	api.GET("/auth/me", authH.Me, authMW)
	api.GET("/customers", (&CustomersHandler{DB: testDB}).List, authMW)
	api.GET("/projects", (&ProjectsHandler{DB: testDB}).List, authMW)
	api.GET("/reports", reports.List, authMW)
	api.GET("/reports/monthly", reports.Monthly, authMW)
	api.PUT("/reports/:id", reports.Update, authMW)
	api.GET("/timesheets/pdf", sheets.PDF, authMW)
	api.PUT("/timesheets/invoiced", sheets.MarkInvoiced, authMW)
	api.PUT("/timesheets/reallocate", sheets.Reallocate, authMW)
	mountTestSPA(e, dist)

	srv := httptest.NewServer(e)
	defer srv.Close()

	page := startChrome(t, chrome)
	defer page.close()
	page.navigate(srv.URL + "/login")
	page.waitText("Sign in", 15*time.Second)
	page.eval(`(() => {
		const set = (el, value) => {
			const proto = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value");
			proto.set.call(el, value);
			el.dispatchEvent(new Event("input", { bubbles: true }));
			el.dispatchEvent(new Event("change", { bubbles: true }));
		};
		set(document.querySelector("#username"), "anders");
		const password = document.querySelector("input[type=password]");
		if (!password) throw new Error("no password field");
		set(password, "browser-secret");
		const button = [...document.querySelectorAll("button")].find((el) => el.textContent.includes("Sign in"));
		if (!button) throw new Error("no sign-in button");
		button.click();
		return "sent";
	})()`)
	page.waitText("Welcome, anders", 15*time.Second)
	page.navigate(srv.URL + "/monthly")
	page.waitText("Monthly report", 15*time.Second)

	page.setMonth("2026-11")
	page.waitText("ov-6202", 15*time.Second)
	text := page.eval(`document.body.innerText`)
	if !strings.Contains(text, "ov-6203") {
		t.Fatalf("November page is missing the overlapping report:\n%s", text)
	}
	nov := callAs(t, fx.user, false, http.MethodGet, "/api/reports/monthly?month=2026-11", nil, "", "", reports.Monthly)
	mustStatus(t, nov, http.StatusOK)
	var novBody struct {
		TotalHM string `json:"total_hm"`
	}
	decodeJSON(t, nov, &novBody)
	if !strings.Contains(text, novBody.TotalHM) {
		t.Fatalf("November page total is not %s:\n%s", novBody.TotalHM, text)
	}

	page.setMonth("2026-06")
	page.waitText("alpha-june", 15*time.Second)
	moved := page.eval(`(async () => {
		const set = (el, value) => {
			const proto = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value");
			proto.set.call(el, value);
			el.dispatchEvent(new Event("input", { bubbles: true }));
			el.dispatchEvent(new Event("change", { bubbles: true }));
		};
		const pick = async (labelText, optionText) => {
			const label = [...document.querySelectorAll("label")].find((el) => el.textContent.includes(labelText));
			if (!label) throw new Error("no label " + labelText);
			const control = document.getElementById(label.htmlFor);
			if (!control) throw new Error("no control for " + labelText);
			control.click();
			const deadline = Date.now() + 3000;
			let option = null;
			while (Date.now() < deadline) {
				option = [...document.querySelectorAll("[data-pc-section=option], [role=option]")].find((el) => el.textContent.includes(optionText));
				if (option) break;
				await new Promise((resolve) => setTimeout(resolve, 50));
			}
			if (!option) throw new Error("no option " + optionText);
			option.dispatchEvent(new PointerEvent("pointerdown", { bubbles: true }));
			option.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
			option.click();
			await new Promise((resolve) => setTimeout(resolve, 100));
		};
		await pick("From project", "Alpha");
		await pick("To project", "Beta");
		const amount = document.querySelector("input[placeholder='1:30']");
		if (!amount) throw new Error("no amount field");
		set(amount, "0:30");
		const move = [...document.querySelectorAll("button")].find((el) => el.textContent.trim() === "Move");
		if (!move) throw new Error("no move button");
		move.click();
		const deadline = Date.now() + 8000;
		let text = "";
		while (Date.now() < deadline) {
			text = document.body.innerText;
			if (text.includes("Time moved") || text.includes("Validation") || text.includes("Error") || text.includes("Sum mismatch")) {
				return text;
			}
			await new Promise((resolve) => setTimeout(resolve, 100));
		}
		return text;
	})()`)
	if !strings.Contains(moved, "Time moved") {
		t.Fatalf("move did not stay on the month total:\n%s", moved)
	}
	text = page.eval(`document.body.innerText`)
	if !strings.Contains(text, "02:00") || !strings.Contains(text, "01:30") || !strings.Contains(text, "00:30") {
		t.Fatalf("month total changed or the split is missing:\n%s", text)
	}

	edited := page.eval(`(async () => {
		const set = (el, value) => {
			const proto = Object.getOwnPropertyDescriptor(window.HTMLTextAreaElement.prototype, "value");
			proto.set.call(el, value);
			el.dispatchEvent(new Event("input", { bubbles: true }));
		};
		const edit = [...document.querySelectorAll("button")].find((el) => el.textContent.trim() === "Edit");
		if (!edit) throw new Error("no edit button");
		edit.click();
		await new Promise((resolve) => setTimeout(resolve, 100));
		const area = [...document.querySelectorAll("textarea")].find((el) => el.value.includes("alpha-june"));
		if (!area) throw new Error("no comment field");
		set(area, "alpha-june fixed");
		const save = [...document.querySelectorAll("button")].find((el) => el.textContent.trim() === "Save");
		if (!save) throw new Error("no save button");
		save.click();
		const deadline = Date.now() + 8000;
		let text = "";
		while (Date.now() < deadline) {
			text = document.body.innerText;
			if (text.includes("Report updated") || text.includes("Validation") || text.includes("Error")) return text;
			await new Promise((resolve) => setTimeout(resolve, 100));
		}
		return text;
	})()`)
	if !strings.Contains(edited, "Report updated") || !strings.Contains(edited, "alpha-june fixed") {
		t.Fatalf("inline edit did not save the comment:\n%s", edited)
	}
	if !strings.Contains(edited, "02:00") {
		t.Fatalf("comment edit changed the month total:\n%s", edited)
	}

	page.clickButton("Mark as invoiced")
	page.waitText("This month is marked invoiced", 15*time.Second)
	disabled := page.eval(`(() => {
		const move = [...document.querySelectorAll("button")].find((el) => el.textContent.trim() === "Move");
		return move && move.disabled ? "disabled" : "enabled";
	})()`)
	if disabled != "disabled" {
		t.Fatalf("move button after invoice: %s", disabled)
	}

	page.clickButton("Generate PDF")
	page.waitText("PDF generated", 15*time.Second)
	page.clickButton("Unmark invoiced")
	page.waitText("Invoice mark cleared", 15*time.Second)
}

func (p *chromePage) setMonth(month string) {
	p.t.Helper()
	p.eval(fmt.Sprintf(`(async () => {
		const target = %q;
		const [year, mon] = target.split("-").map(Number);
		const names = ["Jan","Feb","Mar","Apr","May","Jun","Jul","Aug","Sep","Oct","Nov","Dec"];
		const input = document.getElementById("report-month");
		if (!input) throw new Error("no month field");
		const waitFor = async (fn, what) => {
			const deadline = Date.now() + 3000;
			while (Date.now() < deadline) {
				const found = fn();
				if (found) return found;
				await new Promise((resolve) => setTimeout(resolve, 50));
			}
			throw new Error("timed out waiting for " + what);
		};
		const labelOf = (el) => (el.childNodes[0] && el.childNodes[0].textContent || el.textContent).trim();
		input.click();
		await waitFor(() => document.querySelector("[data-pc-section=month]"), "month list");
		const yearButton = () => document.querySelector("button[aria-label='Choose Year']");
		if (labelOf(yearButton()) !== String(year)) {
			yearButton().click();
			await waitFor(() => document.querySelector("[data-pc-section=year]"), "year list");
			for (let step = 0; step < 20; step++) {
				const cells = [...document.querySelectorAll("[data-pc-section=year]")];
				const hit = cells.find((el) => labelOf(el) === String(year));
				if (hit) {
					hit.click();
					break;
				}
				const nums = cells.map((el) => Number(labelOf(el))).filter((n) => !Number.isNaN(n));
				const goNext = nums.length && Math.max(...nums) < year;
				const label = goNext ? "Next Decade" : "Previous Decade";
				const btn = [...document.querySelectorAll("button")].find((el) => el.getAttribute("aria-label") === label);
				if (!btn) throw new Error("no decade button");
				btn.click();
				await new Promise((resolve) => setTimeout(resolve, 50));
				if (step === 19) throw new Error("year " + year + " not in the list");
			}
			await waitFor(() => document.querySelector("[data-pc-section=month]"), "month list after year");
		}
		const cell = [...document.querySelectorAll("[data-pc-section=month]")].find((el) => labelOf(el) === names[mon - 1]);
		if (!cell) throw new Error("no month " + names[mon - 1]);
		cell.click();
		return input.value;
	})()`, month))
}

func (p *chromePage) clickButton(label string) {
	p.t.Helper()
	p.eval(fmt.Sprintf(`(() => {
		const button = [...document.querySelectorAll("button")].find((el) => el.textContent.includes(%q));
		if (!button) throw new Error("no button " + %q);
		button.click();
		return "clicked";
	})()`, label, label))
}

func webDistDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "web", "dist")
}

func mountTestSPA(e *echo.Echo, dir string) {
	fsys := os.DirFS(dir)
	serveIndex := func(c echo.Context) error {
		b, err := fs.ReadFile(fsys, "index.html")
		if err != nil {
			return echo.ErrNotFound
		}
		return c.HTMLBlob(http.StatusOK, b)
	}
	e.GET("/", serveIndex)
	e.GET("/*", func(c echo.Context) error {
		reqPath := c.Request().URL.Path
		if strings.HasPrefix(reqPath, "/api/") || reqPath == "/healthz" {
			return echo.ErrNotFound
		}
		name := strings.TrimPrefix(path.Clean("/"+reqPath), "/")
		if name == "" || name == "." {
			return serveIndex(c)
		}
		f, err := fsys.Open(name)
		if err == nil {
			info, statErr := f.Stat()
			_ = f.Close()
			if statErr == nil && !info.IsDir() {
				http.FileServer(http.FS(fsys)).ServeHTTP(c.Response(), c.Request())
				return nil
			}
		}
		return serveIndex(c)
	})
}

type chromePage struct {
	t    *testing.T
	cmd  *exec.Cmd
	conn *websocket.Conn
	next int
	data string
}

func startChrome(t *testing.T, bin string) *chromePage {
	t.Helper()
	data, err := os.MkdirTemp("", "ergotime-chrome-")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin,
		"--headless=new",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-dev-shm-usage",
		"--remote-debugging-port=0",
		"--user-data-dir="+data,
		"about:blank",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	port := ""
	done := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			if i := strings.Index(line, "127.0.0.1:"); i >= 0 {
				rest := line[i+len("127.0.0.1:"):]
				n := 0
				for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
					n++
				}
				if n > 0 {
					done <- rest[:n]
					return
				}
			}
		}
		done <- ""
	}()
	select {
	case port = <-done:
	case <-time.After(15 * time.Second):
	}
	if port == "" {
		_ = cmd.Process.Kill()
		t.Fatal("chrome did not open a debugging port")
	}
	var target struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	var body []byte
	var openErr error
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, reqErr := http.NewRequest(http.MethodPut, "http://127.0.0.1:"+port+"/json/new?", nil)
		if reqErr != nil {
			openErr = reqErr
		} else {
			res, doErr := http.DefaultClient.Do(req)
			openErr = doErr
			if doErr == nil {
				body, _ = io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode == http.StatusOK && json.Unmarshal(body, &target) == nil && target.WebSocketDebuggerURL != "" {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("chrome target: %v %s", openErr, body)
		}
		time.Sleep(100 * time.Millisecond)
	}
	conn, _, err := websocket.Dial(context.Background(), target.WebSocketDebuggerURL, nil)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	page := &chromePage{t: t, cmd: cmd, conn: conn, next: 1, data: data}
	page.call("Runtime.enable", nil)
	page.call("Page.enable", nil)
	return page
}

func (p *chromePage) close() {
	if p.conn != nil {
		_ = p.conn.Close(websocket.StatusNormalClosure, "")
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		_, _ = p.cmd.Process.Wait()
	}
	if p.data != "" {
		_ = os.RemoveAll(p.data)
	}
}

func (p *chromePage) navigate(url string) {
	p.t.Helper()
	p.call("Page.navigate", map[string]any{"url": url})
}

func (p *chromePage) eval(expression string) string {
	p.t.Helper()
	raw := p.call("Runtime.evaluate", map[string]any{
		"expression":    expression,
		"awaitPromise":  true,
		"returnByValue": true,
	})
	var result struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails struct {
			Text string `json:"text"`
			Exc  struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		p.t.Fatalf("eval result: %v %s", err, raw)
	}
	if result.ExceptionDetails.Text != "" || result.ExceptionDetails.Exc.Description != "" {
		p.t.Fatalf("page script: %s %s", result.ExceptionDetails.Text, result.ExceptionDetails.Exc.Description)
	}
	var value string
	if len(result.Result.Value) > 0 {
		_ = json.Unmarshal(result.Result.Value, &value)
	}
	return value
}

func (p *chromePage) waitText(want string, timeout time.Duration) {
	p.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = p.eval(`document.body ? document.body.innerText : ""`)
		if strings.Contains(last, want) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	p.t.Fatalf("page did not show %q:\n%s", want, last)
}

func (p *chromePage) call(method string, params any) json.RawMessage {
	p.t.Helper()
	id := p.next
	p.next++
	req := map[string]any{"id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	buf, err := json.Marshal(req)
	if err != nil {
		p.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := p.conn.Write(ctx, websocket.MessageText, buf); err != nil {
		p.t.Fatal(err)
	}
	for {
		_, data, err := p.conn.Read(ctx)
		if err != nil {
			p.t.Fatalf("chrome %s: %v", method, err)
		}
		var msg struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			p.t.Fatalf("chrome %s: %v", method, err)
		}
		if msg.ID != id {
			continue
		}
		if msg.Error.Message != "" {
			p.t.Fatalf("chrome %s: %s", method, msg.Error.Message)
		}
		return msg.Result
	}
}
