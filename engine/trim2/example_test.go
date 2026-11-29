package trim2

import (
	"fmt"
	"strings"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/engine/tokens"
)

// Example_goldenLog pins the figures that docs/technical/trim-2.md and the
// Caveman 5 announcement quote for the golden log fixture: one ledger error and
// its stack frame inside 400 INFO lines. Tokens are the engine's offline
// o200k_base count. The engine line is the structural Engine's log compressor
// on the same input and query: the proxy sends whichever result is smaller, and
// on this log that is the Engine's. If a model, policy, or log-compressor change
// moves these lines, update the two documents in the same change.
func Example_goldenLog() {
	ctx := logContext()
	count := tokens.Default()
	evidence := func(out string) bool {
		return strings.Contains(out, "ledger-db timeout") && strings.Contains(out, "LedgerClient.charge")
	}
	fmt.Printf("input: %d lines, %d tokens\n", lineCount(ctx), count.Count([]byte(ctx)))
	for _, point := range []string{"conservative", "balanced", "aggressive", "max", "smart_max"} {
		res := Compress(ctx, logQuery, Options{Point: point})
		fmt.Printf("%s: %d lines kept, %d tokens, error and frame kept: %v\n",
			point, res.KeptLines, count.Count([]byte(res.Output)), evidence(res.Output))
	}
	store, err := ccr.OpenMemory()
	if err != nil {
		fmt.Println(err)
		return
	}
	defer store.Close()
	eng, err := engine.New(store, nil).Compress([]byte(ctx), engine.Options{Mode: engine.ModeCompress, Query: logQuery})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Printf("engine %s compressor: %d tokens, error and frame kept: %v\n", eng.ContentType, eng.TokensAfter, evidence(string(eng.Output)))
	for _, ask := range []string{"continue", "review the whole log", "ok fix it"} {
		res := Compress(ctx, ask, Options{Point: "smart_max"})
		fmt.Printf("%q: unchanged %v (%s)\n", ask, res.Unchanged && res.Output == ctx, res.Reason)
	}
	// Output:
	// input: 404 lines, 10061 tokens
	// conservative: 42 lines kept, 1051 tokens, error and frame kept: true
	// balanced: 16 lines kept, 376 tokens, error and frame kept: true
	// aggressive: 21 lines kept, 506 tokens, error and frame kept: true
	// max: 12 lines kept, 296 tokens, error and frame kept: true
	// smart_max: 12 lines kept, 296 tokens, error and frame kept: true
	// engine log compressor: 169 tokens, error and frame kept: true
	// "continue": unchanged true (exhaustive query)
	// "review the whole log": unchanged true (exhaustive query)
	// "ok fix it": unchanged true (vague query)
}
