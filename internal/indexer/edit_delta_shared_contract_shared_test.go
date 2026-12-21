package indexer

import "sort"

func contractRowsDiff(got, want []string) (onlyGot, onlyWant []string) {
	have := map[string]int{}
	for _, l := range want {
		have[l]++
	}
	for _, l := range got {
		if have[l] > 0 {
			have[l]--
			continue
		}
		onlyGot = append(onlyGot, l)
	}
	for l, n := range have {
		for ; n > 0; n-- {
			onlyWant = append(onlyWant, l)
		}
	}
	sort.Strings(onlyWant)
	return onlyGot, onlyWant
}
