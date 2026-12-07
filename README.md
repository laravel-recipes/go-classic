# go-classic

Run an existing Laravel PHP app ("Laravel Classic") inside a [Laravel for Go](https://github.com/laravel/go-framework) app, and move it to Go one route, command, job and scheduled task at a time: the strangler-fig pattern.

Laravel for Go serves every route it has claimed. Everything else falls through to the Laravel PHP app, which runs in the same process through [FrankenPHP](https://frankenphp.dev). Both apps share one database, one Redis, one session and one login, so a visitor never notices which side answered. When the PHP app has nothing left, delete it.

This module needs no changes to Laravel for Go. It plugs into the framework's own extension points: a `Bare` route, session, cache and queue drivers, and one middleware.

To start a new strangler app, use the template, [laravel-recipes/laravel-go-strangler](https://github.com/laravel-recipes/laravel-go-strangler). It's already wired up and deploys to Laravel Cloud.

## Packages

**`php`** runs the PHP app.

- `php.Boot` starts PHP and returns an `App` with two `http.Handler`s:
  - `Classic` boots Laravel for every request, like php-fpm, so code with Octane problems runs unchanged.
  - `Octane` sends a request to a Laravel Octane worker, which keeps the app booted. Routes opt in one at a time.
- `app artisan <command>` runs PHP's artisan with the embedded PHP, so the Go binary is the only CLI the app needs.

**`classic`** (the module root) translates Laravel Classic's formats. Laravel for Go already matches Laravel Classic's encryption, cookies, signed URLs, bcrypt and CSRF; this package covers where the two differ:

| Piece | What it does |
| --- | --- |
| `SessionStore`, `RedisSessionStore` | Read and write Laravel Classic's session payloads, including the logged-in user, flash data, errors and old input |
| `RememberCookie` | Middleware that translates the `remember_web_*` cookie both ways |
| `CacheStore`, `RedisCacheStore` | Laravel Classic's cache, with values translated between JSON and PHP's `serialize()`, plus atomic increments, `add` and locks that work across both apps |
| `Queue`, `RedisQueue` | Run jobs Laravel Classic dispatched (PHP payloads are unserialized into the Go job's fields), and send failures to `failed_jobs` where `artisan queue:failed` and `queue:retry` see them |
| `ShareEnv`, `ConfigureDatabase`, `ConfigureRedis`, `CachePrefix` | Make both apps read the same settings: Laravel Cloud's `DATABASE_URL` and `REDIS_URL`, Laravel Classic's `REDIS_*` variables, cookie and cache-key names |

## Wiring it up

```go
// main.go
phpApp, stop := php.Boot(slog.Default())
defer stop()
laravel.Run(bootstrap.Options(phpApp))
```

```go
// bootstrap/app.go, inside laravel.Options
Routes: laravel.Routes{Web: routes.Web, Bare: routes.PHP(phpApp)},
Middleware: func(m *laravel.Middleware, cfg *config.Config) {
	m.Web.Append(classic.RememberCookie{}, auth.Session[models.User]{})
},
SessionStores: map[string]session.Store{"database": classic.SessionStore{}, "redis": classic.RedisSessionStore{}},
CacheStores: map[string]cache.Store{
	"database": classic.CacheStore{Table: "cache", LockTable: "cache_locks"},
	"redis":    classic.RedisCacheStore{},
},
QueueConnections: map[string]queue.Connection{
	// Laravel Classic routes jobs that moved to Go onto the "go" queue: Queue::route(ThankSigner::class, queue: 'go')
	"database": {Driver: classic.Queue{Table: "jobs", FailedTable: "failed_jobs", Connection: "database"}, Queue: "go"},
	"redis":    {Driver: classic.RedisQueue{FailedTable: "failed_jobs", Connection: "redis"}, Queue: "go"},
},
Configure: func(cfg *config.Config, env *config.Env) {
	cfg.Cache.Prefix = env.String("CACHE_PREFIX", classic.CachePrefix(env.String("APP_NAME", "Laravel")))
	classic.ConfigureRedis(cfg)
	classic.ConfigureDatabase(cfg)
},
```

```go
// routes/php.go: everything Go hasn't claimed goes to PHP
func PHP(app *php.App) func(route *routing.Router, cfg *config.Config) {
	return func(route *routing.Router, cfg *config.Config) {
		route.Handle("GET /guestbook", app.Octane) // opted in to Octane
		route.Handle("GET /login", app.Classic).Name("login")
		route.Handle("/", app.Classic)
		route.Handle("/{path...}", app.Classic)
	}
}
```

Building needs an embeddable, thread-safe PHP. Use a [php-embed](https://github.com/laravel-recipes/php-embed) release, and build with `CGO_ENABLED=1` and the tags `nowatcher,nomercure`.

## Requirements and limits

- **PHP app:** Laravel with PHP 8.4 or later, and `session.serialization` set to `json` (Laravel 13's default).
- **Shared storage:** PostgreSQL or MySQL, and optionally Redis. SQLite can't be shared, because two SQLite libraries in one process don't see each other's locks.
- **Auth:** the `web` session guard backed by the `users` table.
- **Not covered yet:**
  - other guards (Sanctum, `api`)
  - tagged cache
  - Redis Cluster
  - jobs Go pushes for a PHP worker to run
  - job chains and batches across the boundary
