package trim2

import "testing"

// FuzzTrim2Compress asserts only that no payload panics the engine: tool
// output reaches Compress unvalidated, so a panic here is a defect reachable
// by payload shape alone.
func FuzzTrim2Compress(f *testing.F) {
	f.Add("line one\nline two\nline three\n", "which line")
	f.Add("diff --git a/src/app/ \nindex 1111111..2222222 100644\n@@ -1,2 +1,2 @@\n-a\n+b\n c\n", "src app build")
	f.Add("diff --git a/x/ \n", "/")
	f.Add("", "")
	f.Add("## Governing Law\n\nThe agreement is governed by Delaware law.\n\nRoutine notice.\n", "governing law")
	f.Add(`{"status":"ok","items":[{"id":1},{"id":2}]}`, "status items")
	f.Fuzz(func(_ *testing.T, context, query string) {
		Compress(context, query, Options{Point: DefaultPoint})
	})
}
