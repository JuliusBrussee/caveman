package trim2

import (
	"fmt"
	"strings"
	"testing"
)

func TestTrimKeepsCommonFailureLines(t *testing.T) {
	for _, failure := range []string{
		"dial tcp 10.0.0.5:5432: connection refused",
		"open /etc/app/key.pem: permission denied",
		"request to ledger timed out after 30s",
		"worker 7 killed by signal 9",
	} {
		t.Run(failure, func(t *testing.T) {
			var log strings.Builder
			log.WriteString("$ kubectl logs deploy/checkout\n")
			for i := 0; i < 400; i++ {
				if i == 150 {
					fmt.Fprintf(&log, "2026-10-11T03:04:%02dZ %s\n", i%60, failure)
					continue
				}
				fmt.Fprintf(&log, "2026-10-11T03:04:%02dZ INFO checkout request %d served in %dms\n", i%60, 1000+i, 10+i%20)
			}
			r := Compress(log.String(), "Which checkout request 1350 latency was served in the deploy log?", Options{Point: "smart_max", AnnotateOmitted: true})
			if r.Unchanged {
				t.Fatal("log was not trimmed")
			}
			if !strings.Contains(r.Output, failure) {
				t.Errorf("failure line was dropped:\n%s", r.Output)
			}
		})
	}
}

// Routine timeouts all over a log must not use up the budget that keeps the one
// explicit error further down.
func TestTrimSoftFailuresDoNotCrowdOutErrors(t *testing.T) {
	const fatal = "panic: nil map write in settle()"
	var log strings.Builder
	for i := 0; i < 900; i++ {
		msg := fmt.Sprintf("INFO checkout request %d served in %dms", 1000+i, 10+i*7%20)
		if i%5 == 0 {
			msg = "INFO probe timed out, retrying"
		}
		if i == 800 {
			msg = fatal
		}
		fmt.Fprintf(&log, "2026-10-11T03:04:%02dZ %s\n", i%60, msg)
	}
	r := Compress(log.String(), "Which checkout request 1350 latency was served in the deploy log?", Options{Point: "smart_max", AnnotateOmitted: true})
	if r.Unchanged {
		t.Fatal("log was not trimmed")
	}
	if !strings.Contains(r.Output, fatal) {
		t.Errorf("explicit error was dropped:\n%s", r.Output)
	}
}

func TestOmittedLogClaimsZeroErrorsOnlyForNormalLines(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  string
	}{
		"unknown lines":     {[]string{"request 1 handled", "worker 7 gave up", "request 2 handled"}, ""},
		"one unknown line":  {[]string{"a INFO ok", "worker 7 gave up", "b INFO ok"}, ""},
		"constant svc only": {[]string{"svc=api a", "svc=api gave up", "svc=api c"}, "all svc=api"},
		"refused":           {[]string{"a INFO ok", "dial: connection refused", "b INFO ok"}, "1 error/fail"},
		"zero timed out":    {[]string{"a INFO x", "b INFO 0 timed out", "c INFO z"}, "verified: 0 errors/warnings; all INFO/Normal"},
		"all info":          {[]string{"a INFO x", "b INFO y", "c INFO z"}, "verified: 0 errors/warnings; all INFO/Normal"},
		"all level=info":    {[]string{"level=info a", "level=info b", "level=info c"}, "verified: 0 errors/warnings; all level=info"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := summarizeOmittedLog(tc.lines); got != tc.want {
				t.Errorf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}
