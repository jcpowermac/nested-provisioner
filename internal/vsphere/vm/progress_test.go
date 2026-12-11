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

package vm

import (
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
)

// progressLines returns a Progress whose lines are collected, plus the collected
// lines, on a clock the test advances.
func progressLines(now *time.Time) (*Progress, *[]string) {
	var lines []string
	log := funcr.New(func(prefix, args string) {
		lines = append(lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 1})
	return &Progress{Log: log, Now: func() time.Time { return *now }}, &lines
}

// The throttle is what keeps the 9GB appliance's upload from writing tens of
// thousands of lines: one line per 5% or per 30s, whichever comes first.
func TestProgressThrottlesToFivePercentOrThirtySeconds(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	p, lines := progressLines(&now)

	p.Progress("disk.vmdk", 1, 100) // 1%: not worth a line yet
	if len(*lines) != 0 {
		t.Fatalf("1%% wrote %d lines, want 0", len(*lines))
	}

	p.Progress("disk.vmdk", 5, 100) // 5%: the first line
	if len(*lines) != 1 {
		t.Fatalf("5%% wrote %d lines, want 1", len(*lines))
	}

	now = now.Add(20 * time.Second)
	p.Progress("disk.vmdk", 9, 100) // under 5% and under 30s: dropped
	if len(*lines) != 1 {
		t.Fatalf("9%% after 20s wrote %d lines, want 1", len(*lines))
	}

	now = now.Add(11 * time.Second)
	p.Progress("disk.vmdk", 9, 100) // same percentage, 31s later: a line
	if len(*lines) != 2 {
		t.Fatalf("9%% after 31s wrote %d lines, want 2", len(*lines))
	}

	if !strings.Contains((*lines)[1], "percent") || !strings.Contains((*lines)[1], "9") {
		t.Fatalf("progress line does not carry the percentage: %q", (*lines)[1])
	}
}

func TestProgressWritesOneFinalLine(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	p, lines := progressLines(&now)

	p.Progress("disk.vmdk", 100, 100) // done on the first sample
	p.Progress("disk.vmdk", 100, 100) // and never again
	if len(*lines) != 1 {
		t.Fatalf("wrote %d final lines, want 1", len(*lines))
	}
}

func TestProgressIgnoresATransferWithNoTotal(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	p, lines := progressLines(&now)

	p.Progress("disk.vmdk", 500, 0) // chunked: no percentage to report
	if len(*lines) != 0 {
		t.Fatalf("wrote %d lines for an unknown total, want 0", len(*lines))
	}
}

func TestImporterProgressSplitsUploadLines(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	p, lines := progressLines(&now)

	name, pct, ok := uploadPercent("\rUploading disk-1.vmdk... (62%, 4.9MiB/s)")
	if !ok || name != "Uploading disk-1.vmdk" || pct != 62 {
		t.Fatalf("uploadPercent = %q, %d, %v", name, pct, ok)
	}

	// The importer's other lines are rare and must survive verbatim: a rejected
	// network mapping appears nowhere else.
	importerProgress(p, "\rUploading disk-1.vmdk... OK\n")
	importerProgress(p, "Warning: network mapping \"VM Network\" not found\n")
	if len(*lines) != 2 {
		t.Fatalf("importer messages gave %d lines, want 2: %v", len(*lines), *lines)
	}
	if !strings.Contains((*lines)[1], "VM Network") {
		t.Fatalf("the warning was not kept verbatim: %q", (*lines)[1])
	}
}

func TestProgressReaderReportsBytesRead(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	p, lines := progressLines(&now)

	r := &progressReader{r: strings.NewReader(strings.Repeat("x", 100)), prog: p, name: "download", total: 100}
	buf := make([]byte, 50)
	for {
		if _, err := r.Read(buf); err != nil {
			break
		}
	}
	// Half the stream is over 5%, so it logs, and the end of it logs the final
	// line: a download that used to say nothing now reports where it got to.
	if len(*lines) != 2 {
		t.Fatalf("read a 100-byte stream and wrote %d lines, want 2: %v", len(*lines), *lines)
	}
	if !strings.Contains((*lines)[1], "percent") {
		t.Fatalf("the final line does not carry the percentage: %q", (*lines)[1])
	}
}
