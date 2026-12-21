package main

import (
	"context"
	"errors"
	"io"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
)

func serve(ctx context.Context) error { return errors.New("serve: not implemented yet") }

// runJob runs a request in this process.
func runJob(ctx context.Context, a *app.App, req engine.Request, stdout io.Writer, fail func(error) int) int {
	j, err := a.Engine.RunNow(ctx, req)
	if err != nil {
		return fail(err)
	}
	return report(a, j, stdout)
}
