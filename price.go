package oar

import (
	"cmp"
	"strings"
)

// Cost estimates what usage u of one call cost on model, from the list
// prices of its family (Families); a model of no known family costs 0.
// Sum the costs of calls, not their usage: a long prompt may cost more.
func Cost(model string, u Usage) float64 {
	m := strings.ToLower(model)
	for fam, f := range Families {
		if strings.Contains(m, fam) {
			in, out := f.In/1e6, f.Out/1e6
			if f.Long > 0 && u.In+u.CacheRead+u.CacheWrite > f.Long {
				in, out = f.LongIn/1e6, f.LongOut/1e6
			}
			return float64(u.In)*in + float64(u.CacheRead)*in*cmp.Or(f.CacheRead, 0.1) + float64(u.CacheWrite)*in*1.25 + float64(u.Out)*out
		}
	}
	return 0
}
