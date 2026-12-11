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
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Step reports one step of a phase: a start line, and exactly one finish line
// carrying the duration and, on failure, the error. With the phase failure line
// it answers "which step is running, how long did it take, and why did it fail"
// from `oc logs` alone.
//
// object is the vSphere object the step works on — a host name, a datacenter —
// and is empty when the step spans all of them.
//
// The returned func must be called with the step's error, nil included.
func Step(ctx context.Context, phase, step, object string) func(error) {
	log := logf.FromContext(ctx).WithValues("phase", phase, "step", step)
	if object != "" {
		log = log.WithValues("object", object)
	}
	log.Info("step started")

	start := time.Now()
	return func(err error) {
		duration := time.Since(start).Round(time.Millisecond)
		if err != nil {
			// INFO, not ERROR: an unreachable vCenter or a 404 is not a bug, and
			// ERROR is where zap attaches the stack trace that buries the message.
			log.Info("step failed", "duration", duration, "error", err.Error())
			return
		}
		log.Info("step finished", "duration", duration)
	}
}
