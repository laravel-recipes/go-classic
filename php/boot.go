package php

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/dunglas/frankenphp"

	classic "github.com/laravel-recipes/go-classic"
)

// Boot readies the process for the Laravel PHP app and starts PHP. Call it
// first thing in main, then pass the App to the routes that fall through to
// PHP and call stop on shutdown:
//
//	phpApp, stop := php.Boot(slog.Default())
//	defer stop()
//	laravel.Run(bootstrap.Options(phpApp))
//
// It:
//   - shares the host's settings with PHP (classic.ShareEnv);
//   - finds php.ini and the PHP app (.classic) next to the executable when
//     PHPRC and CLASSIC_APP_PATH aren't set, as a deployed binary has them;
//   - runs `app artisan <command>` with the embedded PHP and exits, so this
//     binary is the only CLI the app needs;
//   - starts OCTANE_WORKERS (default 2) Laravel Octane workers, for the web
//     server only.
//
// It exits the process if PHP can't start.
func Boot(logger *slog.Logger) (app *App, stop func()) {
	classic.ShareEnv()
	if exe, err := os.Executable(); err == nil {
		for name, file := range map[string]string{"PHPRC": "php.ini", "CLASSIC_APP_PATH": ".classic"} {
			path := filepath.Join(filepath.Dir(exe), file)
			if _, err := os.Stat(path); err == nil && os.Getenv(name) == "" {
				os.Setenv(name, path)
			}
		}
	}
	basePath := os.Getenv("CLASSIC_APP_PATH")

	if len(os.Args) > 1 && os.Args[1] == "artisan" {
		artisan := filepath.Join(basePath, "artisan")
		os.Exit(frankenphp.ExecuteScriptCLI(artisan, append([]string{os.Args[0], artisan}, os.Args[2:]...)))
	}

	workers := 0
	if len(os.Args) < 2 || os.Args[1] == "serve" {
		workers = 2
		if n, err := strconv.Atoi(os.Getenv("OCTANE_WORKERS")); err == nil {
			workers = n
		}
	}

	app, stop, err := Start(basePath, workers, logger)
	if err != nil {
		logger.Error("start PHP", "error", err)
		os.Exit(1)
	}
	return app, stop
}
