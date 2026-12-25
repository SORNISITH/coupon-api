// Package couponapi:
//
//	coupons := couponapi.New(couponapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("shop", "manage")})
//	err := coupons.Init()
//	cents, err := coupons.Check(ctx, "NEW10", user.ID, 3200)      // the discount
//	err = coupons.Use(ctx, tx, "NEW10", user.ID, order.ID)        // with the order in one transaction, tx or nil
//	err = coupons.Release(ctx, order.ID)                          // the order is cancelled
//
// Routes: POST /api/coupons/check  /api/coupons
package couponapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	guardapi "github.com/SORNISITH/guard-api"
	"github.com/gin-gonic/gin"
)

// Coupon [Public]: a discount with a code.
type Coupon struct {
	Code      string `json:"code" db:"code,key,size=40"` // "NEW10"
	Percent   int64  `json:"percent" db:"percent"`       // 10, or Cents
	Cents     int64  `json:"cents" db:"cents"`           // 500 = $5; riel for KHR
	MinCents  int64  `json:"min_cents" db:"min_cents"`   // only for a cart of this price or more
	Most      int64  `json:"most" db:"most"`             // uses of all people, 0 = no limit
	PerUser   int64  `json:"per_user" db:"per_user"`     // uses of one person, 0 = no limit
	Used      int64  `json:"used" db:"used"`             // so far
	StartsAt  int64  `json:"starts_at" db:"starts_at"`   // milliseconds, 0 = now
	EndsAt    int64  `json:"ends_at" db:"ends_at"`       // milliseconds, 0 = no end
	Off       bool   `json:"off" db:"is_off"`            // true = stopped
	CreatedAt int64  `json:"created_at" db:"created_at,index"`
}

// use [Private]: one used coupon.
type use struct {
	Ref    string `db:"ref,key,size=191"` // ID of the order
	Code   string `db:"code,size=40,index"`
	UserID string `db:"user_id,size=191,index"`
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router      gin.IRouter           // r, or nil -> no routes
	Auth        authapi.Authenticator // required with Router
	DB          *sql.DB               // required
	Dialect     string                // "sqlite" (default) | "postgres" | "mysql"
	TablePrefix string                // "nz_coupon_" (default)
	Prefix      string                // "/api/coupons" (default)
	Admin       gin.HandlerFunc       // perms.Require("shop", "manage"); nil -> no admin routes
	Logger      *slog.Logger          // slog.Default() (default)
}

// Module [Public]: saves and counts coupons.
type Module struct {
	config  Config
	coupons dbtable.Table[Coupon]
	uses    dbtable.Table[use]
}

// Error [Public]: a message for the buyer.
type Error struct{ Message string }

// Error [Public]: returns the message.
func (e *Error) Error() string { return e.Message }

var codeText = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{2,39}$`)

// New [Public]: creates the module.
func New(config Config) *Module {
	if config.Dialect == "" {
		config.Dialect = "sqlite"
	}
	if config.TablePrefix == "" {
		config.TablePrefix = "nz_coupon_"
	}
	if config.Prefix == "" {
		config.Prefix = "/api/coupons"
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{config,
		dbtable.Table[Coupon]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "codes"},
		dbtable.Table[use]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "uses"}}
}

// Init [Public]: creates the tables and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.DB == nil || c.Router != nil && c.Auth == nil {
		return errors.New("coupon-api: DB is required, and Auth with Router")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.coupons.Sync(ctx), m.uses.Sync(ctx)); err != nil {
		return fmt.Errorf("coupon-api: %w", err)
	}
	if c.Router == nil {
		return nil
	}
	r := c.Router.Group(c.Prefix, c.Auth.RequireAuth())
	r.POST("/check", guardapi.Limit(20, 20), m.handleCheck) // nobody guesses codes
	if c.Admin != nil {
		r.GET("", c.Admin, m.handleList)
		r.POST("", c.Admin, m.handleSave)
		r.DELETE("/:code", c.Admin, m.handleDelete)
	}
	return nil
}

// Save [Public]: creates or changes a coupon; Used stays.
func (m *Module) Save(ctx context.Context, in Coupon) (Coupon, error) {
	in.Code = tidy(in.Code)
	switch {
	case !codeText.MatchString(in.Code):
		return in, &Error{"code: 3 to 40 letters A-Z, numbers, - and _"}
	case in.Percent < 0 || in.Percent > 100 || in.Cents < 0 || (in.Percent > 0) == (in.Cents > 0):
		return in, &Error{"set percent (1 to 100) or cents"}
	case in.MinCents < 0 || in.Most < 0 || in.PerUser < 0 || in.StartsAt < 0 || in.EndsAt < 0 || in.EndsAt > 0 && in.EndsAt <= in.StartsAt:
		return in, &Error{"a limit or date is not right"}
	}
	in.CreatedAt, in.Used = time.Now().UnixMilli(), 0
	err := dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		table := m.coupons.In(tx)
		old, err := table.Find(ctx, "WHERE code = ?", in.Code)
		if err != nil {
			return err
		}
		if len(old) == 0 {
			return table.Insert(ctx, in)
		}
		in.CreatedAt, in.Used = old[0].CreatedAt, old[0].Used
		_, err = table.Exec(ctx, "UPDATE {t} SET percent = ?, cents = ?, min_cents = ?, most = ?, per_user = ?, starts_at = ?, ends_at = ?, is_off = ? WHERE code = ?",
			in.Percent, in.Cents, in.MinCents, in.Most, in.PerUser, in.StartsAt, in.EndsAt, in.Off, in.Code)
		return err
	})
	return in, err
}

// tidy [Private]: " new10 " -> "NEW10".
func tidy(code string) string { return strings.ToUpper(strings.TrimSpace(code)) }

// List [Public]: returns all coupons, newest first.
func (m *Module) List(ctx context.Context) ([]Coupon, error) {
	return m.coupons.Find(ctx, "ORDER BY created_at DESC, code LIMIT 500")
}

// Delete [Public]: deletes a coupon; old orders keep their price.
func (m *Module) Delete(ctx context.Context, code string) error {
	_, err := m.coupons.Exec(ctx, "DELETE FROM {t} WHERE code = ?", tidy(code))
	return err
}

// Check [Public]: returns the discount for a cart; an *Error is for the buyer.
func (m *Module) Check(ctx context.Context, code, userID string, cents int64) (int64, error) {
	found, err := m.coupons.Find(ctx, "WHERE code = ?", tidy(code))
	if err != nil {
		return 0, err
	}
	now := time.Now().UnixMilli()
	if len(found) == 0 || found[0].Off || found[0].StartsAt > now {
		return 0, &Error{"this coupon does not exist"}
	}
	c := found[0]
	switch {
	case c.EndsAt > 0 && c.EndsAt <= now:
		return 0, &Error{"this coupon has ended"}
	case c.Most > 0 && c.Used >= c.Most:
		return 0, &Error{"this coupon is used up"}
	case cents < c.MinCents:
		return 0, &Error{"the cart is too small for this coupon"}
	}
	if err := m.perUser(ctx, m.uses, c, userID); err != nil {
		return 0, err
	}
	if c.Percent > 0 {
		// Whole and rest apart, so a big price does not overflow.
		return cents/100*c.Percent + cents%100*c.Percent/100, nil
	}
	return min(c.Cents, max(cents, 0)), nil
}

// perUser [Private]: refuses a person who used it too often.
func (m *Module) perUser(ctx context.Context, uses dbtable.Table[use], c Coupon, userID string) error {
	if c.PerUser == 0 {
		return nil
	}
	mine, err := uses.Find(ctx, "WHERE code = ? AND user_id = ? LIMIT ?", c.Code, userID, c.PerUser)
	if err == nil && int64(len(mine)) >= c.PerUser {
		err = &Error{"you used this coupon already"}
	}
	return err
}

// Use [Public]: counts a use for an order; tx is the transaction that saves the order, or nil.
func (m *Module) Use(ctx context.Context, tx *sql.Tx, code, userID, ref string) error {
	if tx == nil {
		return dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error { return m.Use(ctx, tx, code, userID, ref) })
	}
	if ref == "" || len(ref) > 191 {
		return errors.New("coupon-api: the ID of the order is required")
	}
	code = tidy(code)
	now := time.Now().UnixMilli()
	coupons, uses := m.coupons.In(tx), m.uses.In(tx)
	// Locks the coupon, so two orders at the same time never share the last use.
	n, err := coupons.Exec(ctx, "UPDATE {t} SET used = used + 1 WHERE code = ? AND is_off = ? AND (most = 0 OR used < most) AND starts_at <= ? AND (ends_at = 0 OR ends_at > ?)", code, false, now, now)
	if err != nil {
		return err
	}
	if n != 1 {
		return &Error{"this coupon is used up or has ended"}
	}
	found, err := coupons.Find(ctx, "WHERE code = ?", code)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return &Error{"this coupon does not exist"}
	}
	if err := m.perUser(ctx, uses, found[0], userID); err != nil {
		return err
	}
	return uses.Insert(ctx, use{ref, code, userID})
}

// Release [Public]: gives the use of an order back; without a coupon nothing happens.
func (m *Module) Release(ctx context.Context, ref string) error {
	return dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		uses := m.uses.In(tx)
		found, err := uses.Find(ctx, "WHERE ref = ?", ref)
		if err != nil || len(found) == 0 {
			return err
		}
		n, err := uses.Exec(ctx, "DELETE FROM {t} WHERE ref = ?", ref)
		if err != nil || n == 0 {
			return err // released at the same time
		}
		_, err = m.coupons.In(tx).Exec(ctx, "UPDATE {t} SET used = used - 1 WHERE code = ? AND used > 0", found[0].Code)
		return err
	})
}

// answer [Private]: writes the value, or the error.
func (m *Module) answer(c *gin.Context, value any, err error) {
	c.Header("Cache-Control", "no-store")
	var refused *Error
	switch {
	case errors.As(err, &refused):
		c.JSON(http.StatusBadRequest, gin.H{"error": refused.Message})
	case err != nil:
		m.config.Logger.Error("coupon-api: "+c.Request.Method+" "+c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
	case value == nil:
		c.Status(http.StatusNoContent)
	default:
		c.JSON(http.StatusOK, value)
	}
}

// body [Private]: reads the JSON body, or answers 400.
func body(c *gin.Context, into any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if err := c.ShouldBindJSON(into); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return false
	}
	return true
}

// handleCheck [Route]: POST /api/coupons/check
func (m *Module) handleCheck(c *gin.Context) {
	var in struct {
		Code  string
		Cents int64
	}
	user, ok := m.config.Auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"authenticated": false})
		return
	}
	if body(c, &in) {
		cents, err := m.Check(c.Request.Context(), in.Code, user.ID, in.Cents)
		m.answer(c, gin.H{"cents": cents}, err)
	}
}

// handleList [Route]: GET /api/coupons
func (m *Module) handleList(c *gin.Context) {
	coupons, err := m.List(c.Request.Context())
	m.answer(c, coupons, err)
}

// handleSave [Route]: POST /api/coupons
func (m *Module) handleSave(c *gin.Context) {
	var in Coupon
	if body(c, &in) {
		saved, err := m.Save(c.Request.Context(), in)
		m.answer(c, saved, err)
	}
}

// handleDelete [Route]: DELETE /api/coupons/:code
func (m *Module) handleDelete(c *gin.Context) {
	m.answer(c, nil, m.Delete(c.Request.Context(), c.Param("code")))
}
