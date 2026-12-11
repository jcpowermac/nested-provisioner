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

package main

import (
	"flag"
	"testing"

	"go.uber.org/zap/zapcore"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestZapLevelMapsTheVerbosityAlias(t *testing.T) {
	for _, tc := range []struct {
		name           string
		v              int
		verbosityGiven bool
		levelGiven     bool
		wantLevel      string
		wantSet        bool
	}{
		{name: "default leaves the level alone", wantSet: false},
		{name: "-v=0 is info", v: 0, verbosityGiven: true, wantLevel: "info", wantSet: true},
		{name: "-v=2 is debug", v: 2, verbosityGiven: true, wantLevel: "debug", wantSet: true},
		{name: "--zap-log-level wins over -v", v: 2, verbosityGiven: true, levelGiven: true, wantSet: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			level, set := zapLevel(tc.v, tc.verbosityGiven, tc.levelGiven)
			if set != tc.wantSet || level != tc.wantLevel {
				t.Fatalf("zapLevel = %q, %v; want %q, %v", level, set, tc.wantLevel, tc.wantSet)
			}
		})
	}
}

// The level is only "honoured" if it changes what the logger emits, which for
// this code means whether V(1) — the throttled progress detail — is enabled.
func TestZapLevelChangesWhatIsEmitted(t *testing.T) {
	for _, tc := range []struct {
		level     string
		wantDebug bool
	}{
		{level: "info", wantDebug: false},
		{level: "debug", wantDebug: true},
	} {
		t.Run(tc.level, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			opts := zap.Options{Development: true, StacktraceLevel: zapcore.ErrorLevel}
			opts.BindFlags(fs)
			if err := fs.Parse([]string{"--zap-log-level=" + tc.level}); err != nil {
				t.Fatalf("parse: %v", err)
			}
			log := zap.New(zap.UseFlagOptions(&opts))
			if got := log.V(1).Enabled(); got != tc.wantDebug {
				t.Fatalf("--zap-log-level=%s: V(1) enabled = %v, want %v", tc.level, got, tc.wantDebug)
			}
		})
	}
}
