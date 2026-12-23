package standalone

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/JuliusBrussee/caveman/proxy/internal/config"
)

// One snapshot per mount. No file IO for configurations with inline prices only.
type compatPrices struct {
	mu        sync.Mutex
	nextCheck time.Time
	ratios    map[string]float64
}

func (p *compatPrices) lookup(path, model string, now time.Time) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !now.Before(p.nextCheck) {
		p.nextCheck = now.Add(time.Minute)
		if ratios := readCompatPrices(path); ratios != nil {
			p.ratios = ratios
		}
	}
	ratio, ok := p.ratios[model]
	return ratio, ok
}

func readCompatPrices(path string) map[string]float64 {
	const limit = 1 << 20
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil
	}
	// A JSON null must not be interpreted as a zero-cost cache read.
	var raw map[string]*float64
	if json.Unmarshal(data, &raw) != nil || len(raw) == 0 {
		return nil
	}
	ratios := make(map[string]float64, len(raw))
	for model, ratio := range raw {
		if model == "" || strings.TrimSpace(model) != model || ratio == nil || *ratio < 0 || *ratio > 1 {
			return nil
		}
		ratios[model] = *ratio
	}
	return ratios
}

func compatCacheReadMultiplier(mounts map[string]config.CompatConfig) func(string, string) (float64, bool) {
	files := make(map[string]*compatPrices)
	for name, mount := range mounts {
		if mount.CacheReadMultipliersFile != "" {
			files[name] = &compatPrices{}
		}
	}
	return func(path, model string) (float64, bool) {
		name := compatNameFromPath(path)
		mount := mounts[name]
		if prices := files[name]; prices != nil {
			if ratio, ok := prices.lookup(mount.CacheReadMultipliersFile, model, time.Now()); ok {
				return ratio, true
			}
		}
		ratio, ok := mount.CacheReadMultipliers[model]
		return ratio, ok
	}
}
