package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/abundo/ergotime-server/internal/config"
	"github.com/abundo/ergotime-server/internal/database"
	"github.com/abundo/ergotime-server/internal/middleware"
	"github.com/abundo/ergotime-server/internal/models"
	"github.com/labstack/echo/v4"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// testDB is a throwaway PostgreSQL. The development database named
// "ergotime" is refused. SQLite cannot stand in: report seq uses nextval,
// and the partial unique indexes are Postgres.
var testDB *gorm.DB

func TestMain(m *testing.M) {
	dsn, cleanup, started, err := preparePostgres()
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		if started {
			fmt.Fprintf(os.Stderr, "postgres test database: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "postgres tests will skip: %v\n", err)
		os.Exit(m.Run())
	}
	db, err := database.Connect(&config.Config{
		Server: config.ServerConfig{Mode: "release"},
		Database: config.DatabaseConfig{
			Host:         dsn.host,
			Port:         dsn.port,
			User:         dsn.user,
			Password:     dsn.password,
			Name:         dsn.name,
			SSLMode:      "disable",
			MaxOpenConns: 5,
			MaxIdleConns: 2,
		},
	})
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		fmt.Fprintf(os.Stderr, "postgres test database: %v\n", err)
		os.Exit(1)
	}
	db.Logger = logger.Default.LogMode(logger.Silent)
	testDB = db
	sqlDB, err := db.DB()
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		fmt.Fprintf(os.Stderr, "postgres test database: %v\n", err)
		os.Exit(1)
	}
	// os.Exit skips defers, so close and remove the container on the way out.
	code := m.Run()
	_ = sqlDB.Close()
	if cleanup != nil {
		cleanup()
	}
	os.Exit(code)
}

type pgDSN struct {
	host     string
	port     int
	user     string
	password string
	name     string
}

// preparePostgres uses ERGOTIME_TEST_DSN when it names a throwaway database.
// Otherwise it starts postgres:16-alpine with podman on an ephemeral port.
// started is true once a container exists, so a later failure fails the run
// instead of quietly skipping.
func preparePostgres() (pgDSN, func(), bool, error) {
	if raw := strings.TrimSpace(os.Getenv("ERGOTIME_TEST_DSN")); raw != "" {
		dsn, err := parseDSN(raw)
		return dsn, nil, true, err
	}
	if _, err := exec.LookPath("podman"); err != nil {
		return pgDSN{}, nil, false, fmt.Errorf("podman is not installed and ERGOTIME_TEST_DSN is unset")
	}
	name := fmt.Sprintf("ergotime-pgtest-%d", os.Getpid())
	run := exec.Command("podman", "run", "-d", "--rm", "--name", name,
		"-e", "POSTGRES_USER=ergotime",
		"-e", "POSTGRES_PASSWORD=ergotime",
		"-e", "POSTGRES_DB=ergotime_test",
		"-p", "127.0.0.1::5432",
		"docker.io/library/postgres:16-alpine")
	out, err := run.CombinedOutput()
	if err != nil {
		return pgDSN{}, nil, false, fmt.Errorf("podman run: %w: %s", err, bytes.TrimSpace(out))
	}
	cleanup := func() {
		_ = exec.Command("podman", "rm", "-f", name).Run()
	}
	var ready error
	for i := 0; i < 60; i++ {
		ready = exec.Command("podman", "exec", name, "pg_isready", "-U", "ergotime", "-d", "ergotime_test").Run()
		if ready == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if ready != nil {
		return pgDSN{}, cleanup, true, fmt.Errorf("postgres did not become ready: %w", ready)
	}
	portOut, err := exec.Command("podman", "port", name, "5432/tcp").Output()
	if err != nil {
		return pgDSN{}, cleanup, true, fmt.Errorf("podman port: %w", err)
	}
	mapped := strings.TrimSpace(string(portOut))
	if i := strings.IndexByte(mapped, '\n'); i >= 0 {
		mapped = mapped[:i]
	}
	colon := strings.LastIndex(mapped, ":")
	if colon < 0 {
		return pgDSN{}, cleanup, true, fmt.Errorf("cannot parse published port %q", mapped)
	}
	var port int
	if _, err := fmt.Sscan(mapped[colon+1:], &port); err != nil || port <= 0 {
		return pgDSN{}, cleanup, true, fmt.Errorf("cannot parse published port %q", mapped)
	}
	return pgDSN{
		host: "127.0.0.1", port: port,
		user: "ergotime", password: "ergotime", name: "ergotime_test",
	}, cleanup, true, nil
}

func parseDSN(raw string) (pgDSN, error) {
	fields := map[string]string{}
	for _, part := range strings.Fields(raw) {
		key, val, ok := strings.Cut(part, "=")
		if !ok {
			return pgDSN{}, fmt.Errorf("ERGOTIME_TEST_DSN has %q, want key=value pairs", part)
		}
		fields[key] = val
	}
	name := fields["dbname"]
	if name == "" || name == "ergotime" {
		return pgDSN{}, fmt.Errorf("ERGOTIME_TEST_DSN must name a throwaway database, not %q", name)
	}
	var port int
	if _, err := fmt.Sscan(fields["port"], &port); err != nil || port <= 0 {
		return pgDSN{}, fmt.Errorf("ERGOTIME_TEST_DSN needs a port")
	}
	host := fields["host"]
	if host == "" {
		host = "127.0.0.1"
	}
	return pgDSN{
		host: host, port: port,
		user: fields["user"], password: fields["password"], name: name,
	}, nil
}

type pgFixture struct {
	user     int64
	other    int64
	admin    int64
	customer int64
	projA    int64
	projB    int64
	projC    int64
}

func requirePG(t *testing.T) (pgFixture, *ReportsHandler, *TimesheetsHandler) {
	t.Helper()
	if testDB == nil {
		t.Skip("PostgreSQL is not available")
	}
	if err := testDB.Exec(`
		TRUNCATE TABLE day_share, report_line, report, project, customer, users RESTART IDENTITY CASCADE
	`).Error; err != nil {
		t.Fatalf("reset database: %v", err)
	}
	if err := testDB.Exec(`SELECT setval('report_seq_seq', 1, false)`).Error; err != nil {
		t.Fatalf("reset report seq: %v", err)
	}
	mkUser := func(name string, admin bool, tz string) int64 {
		t.Helper()
		u := models.User{Name: name, PasswordHash: "x", Active: true, IsAdmin: admin, Timezone: tz}
		if err := testDB.Create(&u).Error; err != nil {
			t.Fatalf("user %s: %v", name, err)
		}
		return u.ID
	}
	fx := pgFixture{
		user:  mkUser("anders", false, "UTC"),
		other: mkUser("other", false, "UTC"),
		admin: mkUser("admin", true, "UTC"),
	}
	cust := models.Customer{Name: "Acme", Active: true}
	if err := testDB.Create(&cust).Error; err != nil {
		t.Fatal(err)
	}
	fx.customer = cust.ID
	mkProj := func(name string, def bool) int64 {
		t.Helper()
		p := models.Project{
			CustomerID: cust.ID, Name: name, Unit: "hours", Active: true, IsDefault: def,
		}
		if err := testDB.Create(&p).Error; err != nil {
			t.Fatalf("project %s: %v", name, err)
		}
		return p.ID
	}
	fx.projA = mkProj("Alpha", true)
	fx.projB = mkProj("Beta", false)
	fx.projC = mkProj("Gamma", false)
	return fx, &ReportsHandler{DB: testDB}, &TimesheetsHandler{DB: testDB}
}

func callAs(t *testing.T, userID int64, admin bool, method, target string, body any, paramName, paramValue string, h echo.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	e := echo.New()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, rdr)
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	if paramName != "" {
		c.SetParamNames(paramName)
		c.SetParamValues(paramValue)
	}
	c.Set(middleware.ContextUserID, userID)
	c.Set(middleware.ContextIsAdmin, admin)
	if err := h(c); err != nil {
		e.HTTPErrorHandler(err, c)
	}
	return rec
}

func mustStatus(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body.String())
	}
}

func errorMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body: %v (%s)", err, rec.Body.String())
	}
	return body.Message
}

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder, dest any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dest); err != nil {
		t.Fatalf("json: %v (%s)", err, rec.Body.String())
	}
}

func reportCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := testDB.Model(&models.Report{}).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func loadReport(t *testing.T, id int64) models.Report {
	t.Helper()
	var r models.Report
	if err := testDB.First(&r, id).Error; err != nil {
		t.Fatal(err)
	}
	return r
}

func shareSeconds(t *testing.T, userID, customerID int64, day string, projectID int64) int64 {
	t.Helper()
	var row models.DayShare
	err := testDB.Where(
		"user_id = ? AND customer_id = ? AND day = ? AND project_id = ?",
		userID, customerID, day, projectID,
	).First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return row.Seconds
}

func shareRows(t *testing.T, userID, customerID int64, day string) int64 {
	t.Helper()
	var n int64
	if err := testDB.Model(&models.DayShare{}).Where(
		"user_id = ? AND customer_id = ? AND day = ?", userID, customerID, day,
	).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}
