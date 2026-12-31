package main

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAuditRetentionSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var warnings bytes.Buffer
		var calls atomic.Int32
		stop := startAuditRetention(t.Context(), func(context.Context) error {
			if calls.Add(1) == 1 {
				return errors.New("sensitive database details")
			}
			return nil
		}, &warnings)
		check := func(want int32) {
			t.Helper()
			synctest.Wait()
			if got := calls.Load(); got != want {
				t.Errorf("got %d passes, want %d", got, want)
			}
			if got := warnings.String(); got != "warning: cloud audit retention failed; will retry at the next scheduled pass\n" {
				t.Errorf("unexpected warning: %q", got)
			}
		}
		check(1)
		time.Sleep(24*time.Hour - time.Second)
		check(1)
		time.Sleep(time.Second)
		check(2)
		time.Sleep(24 * time.Hour)
		check(3)
		stop()
		time.Sleep(24 * time.Hour)
		check(3)
	})
}

func TestAuditRetentionStopJoinsActivePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var warnings bytes.Buffer
		finished := make(chan struct{})
		stop := startAuditRetention(t.Context(), func(ctx context.Context) error {
			<-ctx.Done()
			close(finished)
			return ctx.Err()
		}, &warnings)
		synctest.Wait()
		stop()
		select {
		case <-finished:
		default:
			t.Fatal("stop returned before the pass finished")
		}
		if warnings.Len() != 0 {
			t.Errorf("shutdown logged a failure: %q", &warnings)
		}
	})
}
