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
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
)

const (
	// progressPercent is how far an item must move before another line is worth
	// writing.
	progressPercent = 5
	// progressInterval is the fallback for a slow transfer: it still says it is
	// alive, and roughly how far it got.
	progressInterval = 30 * time.Second
)

// Progress throttles a transfer's reporting to one line per 5% or per 30s,
// whichever comes first, plus one final line per item. Unthrottled, the OVF
// importer writes a line every ~100ms, which for the 9GB vCenter OVA is tens of
// thousands of lines around the one line that matters.
type Progress struct {
	// Log receives the lines at V(1): progress is detail, the per-step lines are
	// what INFO is for.
	Log logr.Logger
	// Now is the clock; nil uses time.Now.
	Now func() time.Time

	item  string
	pct   int64
	at    time.Time
	final bool
}

// Progress records that name is done of total.
func (p *Progress) Progress(name string, done, total int64) {
	if total <= 0 {
		// No Content-Length, so no percentage to report.
		return
	}
	now := p.now()
	pct := done * 100 / total
	if name != p.item {
		// A new item starts its own burst, and the previous one already logged
		// its final line.
		p.item, p.pct, p.at, p.final = name, 0, now, false
	}
	if pct < 100 && pct < p.pct+progressPercent && now.Sub(p.at) < progressInterval {
		return
	}
	if pct >= 100 && p.final {
		return
	}
	p.Log.V(1).Info("transfer progress", "item", name, "percent", pct)
	p.pct, p.at, p.final = pct, now, pct >= 100
}

func (p *Progress) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// progressReader reports how much of a stream has been read, so a download that
// says nothing for half an hour says where it is instead.
type progressReader struct {
	r     io.Reader
	prog  *Progress
	name  string
	total int64
	done  int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	p.prog.Progress(p.name, p.done, p.total)
	return n, err
}

// importerProgress routes one of the importer's log lines: its ~100ms upload
// progress through the throttle, and everything else — a warning about a rejected
// network mapping, the final OK — straight through, because those are rare and
// the only place some failures appear.
func importerProgress(p *Progress, msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if name, pct, ok := uploadPercent(msg); ok {
		p.Progress(name, pct, 100)
		return
	}
	p.Log.Info("ovf importer", "message", msg)
}

// uploadPercent splits the importer's "Uploading disk.vmdk... (62%, 4.9MiB/s)"
// into its item and its percentage.
func uploadPercent(msg string) (string, int64, bool) {
	open := strings.LastIndex(msg, "(")
	if open < 0 || !strings.HasSuffix(msg, ")") {
		return "", 0, false
	}
	number, _, _ := strings.Cut(msg[open+1:], "%")
	pct, err := strconv.ParseInt(strings.TrimSpace(number), 10, 64)
	if err != nil {
		return "", 0, false
	}
	return strings.TrimSuffix(strings.TrimSpace(msg[:open]), "..."), pct, true
}
