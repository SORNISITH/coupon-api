package couponapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbconnector "github.com/SORNISITH/db-connector"
	"github.com/gin-gonic/gin"
)

type testAuth struct{}

func (testAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id}, id != ""
}

func (testAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }

func (a testAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

func call(t *testing.T, r http.Handler, user, method, path, body string, status int, into any) string {
	t.Helper()
	q := httptest.NewRequest(method, path, strings.NewReader(body))
	q.Header.Set("X-User", user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	if w.Code != status {
		t.Fatalf("%s %s %s: %d, want %d: %s", user, method, path, w.Code, status, w.Body)
	}
	if into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatal(err, w.Body)
		}
	}
	return w.Body.String()
}

func TestCoupon(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, []string{"codes", "uses"}, func(t *testing.T, db *sql.DB, dialect, table string) {
		ctx, r := t.Context(), gin.New()
		m := New(Config{Router: r, Auth: testAuth{}, DB: db, Dialect: dialect, TablePrefix: table, Admin: onlyBoss})
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		save := func(c Coupon) {
			t.Helper()
			if _, err := m.Save(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		check := func(code, user string, cents, want int64, problem string) {
			t.Helper()
			got, err := m.Check(ctx, code, user, cents)
			var refused *Error
			if got != want || (problem == "") != (err == nil) || err != nil && (!errors.As(err, &refused) || !strings.Contains(err.Error(), problem)) {
				t.Error(code, got, err)
			}
		}
		for _, wrong := range []Coupon{{Code: "A", Percent: 5}, {Code: "NONE"}, {Code: "BOTH", Percent: 5, Cents: 5}, {Code: "BIG", Percent: 101}, {Code: "TIME", Cents: 5, StartsAt: 9, EndsAt: 8}} {
			if _, err := m.Save(ctx, wrong); err == nil {
				t.Error("accepted: ", wrong)
			}
		}
		now := time.Now().UnixMilli()
		save(Coupon{Code: " new10 ", Percent: 10, MinCents: 1000, Most: 3, PerUser: 1})
		save(Coupon{Code: "FIVE", Cents: 500})
		save(Coupon{Code: "OLD", Cents: 500, EndsAt: now - 1})
		save(Coupon{Code: "SOON", Cents: 500, StartsAt: now + 60_000})
		save(Coupon{Code: "STOP", Cents: 500, Off: true})
		check("new10", "ann", 3255, 325, "")
		check("NEW10", "ann", 999, 0, "too small")
		check("FIVE", "ann", 300, 300, "") // never below zero
		check("OLD", "ann", 3000, 0, "ended")
		check("SOON", "ann", 3000, 0, "not exist")
		check("STOP", "ann", 3000, 0, "not exist")
		check("OTHER", "ann", 3000, 0, "not exist")

		// Many orders at the same time: only 3 uses.
		var all sync.WaitGroup
		var mu sync.Mutex
		done := []string{}
		for i := range 8 {
			all.Go(func() {
				for { // a database can ask to try again
					user := fmt.Sprint("user", i)
					err := m.Use(ctx, nil, "new10", user, "order-"+user)
					var refused *Error
					if err == nil {
						mu.Lock()
						done = append(done, user)
						mu.Unlock()
					} else if !errors.As(err, &refused) {
						time.Sleep(5 * time.Millisecond)
						continue
					}
					return
				}
			})
		}
		all.Wait()
		if len(done) != 3 {
			t.Fatal("used ", len(done), " times")
		}
		check("NEW10", "ann", 3000, 0, "used up")
		for range 2 {
			if err := errors.Join(m.Release(ctx, "order-"+done[0]), m.Release(ctx, "unknown")); err != nil {
				t.Fatal(err)
			}
		}
		check("NEW10", done[0], 3000, 300, "")
		check("NEW10", done[1], 3000, 0, "already")
		if err := m.Use(ctx, nil, "NEW10", done[1], "again"); err == nil {
			t.Error("one person used it twice")
		}
		save(Coupon{Code: "NEW10", Percent: 20})
		check("NEW10", done[1], 3000, 600, "")

		call(t, r, "ann", "GET", "/api/coupons", "", 403, nil)
		call(t, r, "", "POST", "/api/coupons/check", "{}", 401, nil)
		var out struct{ Cents int64 }
		if call(t, r, "ann", "POST", "/api/coupons/check", `{"code":"five","cents":3000}`, 200, &out); out.Cents != 500 {
			t.Error(out)
		}
		call(t, r, "boss", "POST", "/api/coupons", `{"code":"web","cents":100}`, 200, nil)
		var list []Coupon
		if call(t, r, "boss", "GET", "/api/coupons", "", 200, &list); len(list) != 6 {
			t.Error(len(list))
		}
		call(t, r, "boss", "DELETE", "/api/coupons/web", "", 204, nil)
	})
}

func onlyBoss(c *gin.Context) {
	if c.GetHeader("X-User") != "boss" {
		c.AbortWithStatus(http.StatusForbidden)
	}
}

func eachDatabase(t *testing.T, names []string, test func(t *testing.T, db *sql.DB, dialect, table string)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			table := fmt.Sprintf("nz_test_%d", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				for _, name := range names {
					if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + table + name); err != nil {
						t.Error(err)
					}
				}
				db.Close()
			})
			test(t, db.DB, name, table)
		})
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
