// Package php runs the Laravel PHP application a Laravel for Go app is replacing,
// embedded in the same process through FrankenPHP. Routes the Go app hasn't
// claimed are handed to it.
package php

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/dunglas/frankenphp"
)

// App serves the Laravel PHP app in two modes. Classic boots Laravel for
// every request, like php-fpm, so code that keeps state in statics or
// singletons behaves as it always has. Octane sends the request to a Laravel
// Octane worker that keeps the app booted between requests, which is much
// faster but only safe for code written for Octane. Routes opt in to Octane
// one at a time in the app's routes.
type App struct {
	Classic, Octane http.Handler
}

// octaneWorker is Laravel Octane's FrankenPHP worker script, in public/.
const octaneWorker = "frankenphp-worker.php"

// Start boots PHP for the Laravel PHP app at basePath and starts
// octaneWorkers Laravel Octane workers; with none, Octane routes run in
// classic mode too. Call the returned stop function on shutdown.
func Start(basePath string, octaneWorkers int, logger *slog.Logger) (*App, func(), error) {
	basePath, err := filepath.Abs(basePath)
	if err != nil {
		return nil, nil, err
	}
	public := filepath.Join(basePath, "public")
	server, err := frankenphp.NewServer(public, frankenphp.WithServerLogger(logger))
	if err != nil {
		return nil, nil, err
	}
	options := []frankenphp.Option{frankenphp.WithServer(server), frankenphp.WithLogger(logger)}
	if octaneWorkers > 0 {
		// Worker threads come out of the thread pool, so leave classic
		// requests the threads they had...
		options = append(options,
			frankenphp.WithNumThreads(4+octaneWorkers),
			frankenphp.WithWorkers("octane", filepath.Join(public, octaneWorker), octaneWorkers,
				frankenphp.WithWorkerEnv(map[string]string{"APP_BASE_PATH": basePath})),
		)
	}
	if err := frankenphp.Init(options...); err != nil {
		return nil, nil, err
	}

	app := &App{Classic: handler(server, public, "/index.php", "php", logger)}
	app.Octane = app.Classic
	if octaneWorkers > 0 {
		app.Octane = handler(server, public, "/"+octaneWorker, "php-octane", logger)
	}
	return app, frankenphp.Shutdown, nil
}

// handler serves files under public/ directly and sends every other request
// to script, keeping the original URI, like Laravel PHP's own nginx or Caddy
// config. FrankenPHP hands a request for the Octane worker's script to that
// worker, as Octane's Caddyfile does with try_files.
func handler(server *frankenphp.Server, public, script, servedBy string, logger *slog.Logger) http.Handler {
	files := http.FileServer(http.Dir(public))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && filepath.Ext(r.URL.Path) != ".php" {
			if info, err := os.Stat(filepath.Join(public, filepath.FromSlash(filepath.Clean(r.URL.Path)))); err == nil && !info.IsDir() {
				w.Header().Set("X-Served-By", "php-static")
				files.ServeHTTP(w, r)
				return
			}
		}

		w.Header().Set("X-Served-By", servedBy)
		front := r.Clone(r.Context())
		front.URL.Path, front.URL.RawPath = script, ""
		if err := server.ServeHTTP(w, front, frankenphp.WithOriginalRequest(r)); err != nil {
			logger.Error("PHP request failed", "path", r.URL.Path, "error", err)
		}
	})
}
