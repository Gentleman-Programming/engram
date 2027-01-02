package main

import (
	"context"
	"fmt"
	"io"
	"time"
)

func startAuditRetention(parent context.Context, prune func(context.Context) error, warnings io.Writer) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if err := prune(ctx); err != nil && ctx.Err() == nil {
				_, _ = fmt.Fprintln(warnings, "warning: cloud audit retention failed; will retry at the next scheduled pass")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
