/*
Copyright 2026 The nested-provisioner Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// capturedContext returns a context whose logger collects its lines.
func capturedContext() (context.Context, *[]string) {
	var lines []string
	log := funcr.New(func(prefix, args string) {
		lines = append(lines, prefix+" "+args)
	}, funcr.Options{})
	return logf.IntoContext(context.Background(), log), &lines
}

func TestStepLogsStartAndFinishWithDuration(t *testing.T) {
	ctx, lines := capturedContext()

	done := Step(ctx, "vms", "host", "esxi-0")
	done(nil)

	if len(*lines) != 2 {
		t.Fatalf("one step wrote %d lines, want a start and a finish: %v", len(*lines), *lines)
	}
	if !strings.Contains((*lines)[0], "step started") {
		t.Fatalf("no start line: %q", (*lines)[0])
	}
	for _, want := range []string{"step finished", "phase", "vms", "step", "host", "object", "esxi-0", "duration"} {
		if !strings.Contains((*lines)[1], want) {
			t.Fatalf("finish line does not carry %q: %q", want, (*lines)[1])
		}
	}
}

func TestStepLogsAFailureWithItsMessageAndNoStack(t *testing.T) {
	ctx, lines := capturedContext()

	done := Step(ctx, "preflight", "ovfUrls", "")
	done(errors.New("media.vcenter.ovfURL https://example.invalid/vc.ova returned 404"))

	if len(*lines) != 2 {
		t.Fatalf("a failed step wrote %d lines, want a start and a failure: %v", len(*lines), *lines)
	}
	// The message survives; the line is INFO, which is where zap stops attaching
	// a stack trace (main.go sets --zap-stacktrace-level to error).
	if !strings.Contains((*lines)[1], "step failed") || !strings.Contains((*lines)[1], "returned 404") {
		t.Fatalf("failure line lost the message: %q", (*lines)[1])
	}
	if strings.Contains((*lines)[1], "goroutine") || strings.Contains((*lines)[1], ".go:") {
		t.Fatalf("failure line carries a stack: %q", (*lines)[1])
	}
}
