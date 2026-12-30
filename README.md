# coupon-api: Discount codes with an end date and a limit

**[Example](https://sornisith.github.io/example/coupon-api)**

Coupons in percent or money, with first day, last day, smallest cart and maximum uses. A use counts in the same transaction as the order, so the last coupon is never used twice.

## Configuration

```go
coupons := couponapi.New(couponapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("shop", "manage")})
err := coupons.Init()

cents, err := coupons.Check(ctx, "NEW10", user.ID, 3200) // the discount
err = coupons.Use(ctx, tx, "NEW10", user.ID, order.ID)   // in the transaction of the order
err = coupons.Release(ctx, order.ID)                     // the order is cancelled
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Router` | `gin.IRouter` | none = no routes |
| `Auth` | `authapi.Authenticator` | required with `Router` |
| `Admin` | `gin.HandlerFunc` | none = no admin routes |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `TablePrefix` | `string` | `"nz_coupon_"` |
| `Prefix` | `string` | `"/api/coupons"` |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
_, err := coupons.Save(ctx, couponapi.Coupon{
	Code: "NEW10", Percent: 10, // or Cents: 500
	MinCents: 2000, Most: 100, PerUser: 1,
	EndsAt: time.Now().AddDate(0, 1, 0).UnixMilli(),
})

var refused *couponapi.Error
if errors.As(err, &refused) {
	show(refused.Message) // for the buyer
}
```

## API

- `couponapi.New(config Config) *Module`, `(m *Module) Init() error`
- `Check(ctx, code, userID, cents) (discount int64, err error)`, `Use(ctx, tx, code, userID, ref) error`, `Release(ctx, ref) error`
- `Save(ctx, Coupon) (Coupon, error)`, `List(ctx) ([]Coupon, error)`, `Delete(ctx, code) error`
- `couponapi.Coupon`: `Code`, `Percent`, `Cents`, `MinCents`, `Most`, `PerUser`, `Used`, `StartsAt`, `EndsAt`, `Off`; `0` = no limit

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `POST` | `/api/coupons/check` `{"code": "NEW10", "cents": 3200}` | `{"cents": 320}`, the discount; `400` with the reason |
| `GET` `POST` | `/api/coupons` | all coupons / saved coupon, only with `Admin` |
| `DELETE` | `/api/coupons/:code` | `204`, only with `Admin` |

## Limits

- One coupon for each order.
- `Check` alone does not count: call `Use` with the order.
- Without a user ID `PerUser` cannot be checked.
