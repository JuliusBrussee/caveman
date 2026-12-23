package trim2

import (
	"fmt"
	"strings"
	"testing"
)

func issue1654SlowestLog() string {
	var b strings.Builder
	for i := 0; i < 150; i++ {
		ms := 5 + i*6
		path := fmt.Sprintf("/api/v%d/item/%d", 1+i%3, 9800+i)
		if i == 73 {
			ms = 4321
			path = "/api/v3/item/9875"
		}
		fmt.Fprintf(&b, `{"level":"info","ts":"2026-12-01T10:%02d:%02dZ","svc":"api","path":%q,"response":{"status":200},"ms":%d}`+"\n", i/60, i%60, path, ms)
	}
	return b.String()
}

func TestIssue1654SlowestOutlierKept(t *testing.T) {
	ctx := issue1654SlowestLog()
	query := "which path had the slowest request? Give the path."
	for _, point := range []string{"smart_max", "max", "aggressive"} {
		res := Compress(ctx, query, Options{Point: point, AnnotateOmitted: true})
		if res.Unchanged {
			t.Fatalf("Compress returned unchanged at %s: %s", point, res.Reason)
		}
		if !strings.Contains(res.Output, `"path":"/api/v3/item/9875"`) || !strings.Contains(res.Output, `"ms":4321`) {
			t.Fatalf("expected output to retain /api/v3/item/9875 with ms=4321 at %s, got output without the outlier", point)
		}
		if res.RemovedLines == 0 || !strings.Contains(res.Output, "…") {
			t.Fatalf("expected a compressed view with an omission marker at %s:\n%s", point, res.Output)
		}
		if strings.Contains(res.Output, "verified:") {
			t.Fatalf("extreme-query omission marker makes a verified claim:\n%s", res.Output)
		}
		for _, line := range strings.Split(res.Output, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "…") && strings.Contains(line, "(") {
				t.Fatalf("extreme-query omission marker is not neutral:\n%s", res.Output)
			}
		}
	}
}

func TestIssue1654KeepsTiedAndUnknownTimingRows(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 90; i++ {
		path := fmt.Sprintf("/api/v1/item/%d", i)
		line := fmt.Sprintf(`{"level":"info","svc":"api","path":%q,"ms":%d}`, path, 20+i)
		switch i {
		case 12, 61:
			line = fmt.Sprintf(`{"level":"info","svc":"api","path":%q,"ms":9999}`, path)
		case 33:
			line = fmt.Sprintf(`{"level":"info","svc":"api","path":%q}`, path)
		case 45:
			line = fmt.Sprintf(`{"level":"info","svc":"api","path":%q,"ms":null}`, path)
		case 72:
			line = fmt.Sprintf(`{"level":"info","svc":"api","path":%q,"ms":"invalid"}`, path)
		}
		b.WriteString(line + "\n")
	}
	res := Compress(b.String(), "Which requests were slowest?", Options{Point: "max", AnnotateOmitted: true})
	if res.Unchanged {
		t.Fatalf("Compress returned unchanged: %s", res.Reason)
	}
	for _, path := range []string{"/api/v1/item/12", "/api/v1/item/61", "/api/v1/item/33", "/api/v1/item/45", "/api/v1/item/72"} {
		if !strings.Contains(res.Output, path) {
			t.Errorf("tied extreme or unclassifiable timing record %s was omitted:\n%s", path, res.Output)
		}
	}
	if strings.Contains(res.Output, "verified:") {
		t.Fatalf("unclassifiable timing records were covered by a verified summary:\n%s", res.Output)
	}
}

func TestIssue1654MinimumKeepsTiedExtrema(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 90; i++ {
		ms := 20 + i
		if i == 17 || i == 68 {
			ms = 1
		}
		fmt.Fprintf(&b, `{"level":"info","svc":"api","path":"/api/v2/item/%d","ms":%d}`+"\n", i, ms)
	}
	res := Compress(b.String(), "Which paths had the minimum response time?", Options{Point: "aggressive", AnnotateOmitted: true})
	if res.Unchanged {
		t.Fatalf("Compress returned unchanged: %s", res.Reason)
	}
	for _, path := range []string{"/api/v2/item/17", "/api/v2/item/68"} {
		if !strings.Contains(res.Output, path) {
			t.Errorf("tied minimum record %s was omitted:\n%s", path, res.Output)
		}
	}
}

func TestIssue1654UnresolvedExtremeUsesNeutralMarker(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 90; i++ {
		fmt.Fprintf(&b, `{"level":"info","svc":"api","path":"/api/v%d/item/%d","message":"routine request completed successfully"}`+"\n", 1+i%3, 9800+i)
	}
	res := Compress(b.String(), "Which path had the maximum numerical value?", Options{Point: "max", AnnotateOmitted: true})
	if res.Unchanged || res.RemovedLines == 0 {
		t.Fatalf("expected an unresolved extreme query to use a neutral compressed view, got unchanged=%v reason=%q:\n%s", res.Unchanged, res.Reason, res.Output)
	}
	if strings.Contains(res.Output, "verified:") {
		t.Fatalf("unresolved extreme query received a verified omission summary:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "…") {
		t.Fatalf("expected a neutral omission marker:\n%s", res.Output)
	}
}
