package gtfo

var scanSuffixes = indexSuffixes(".env", ".env.vault")

// One lookup covers all suffixes of the same length.
func indexSuffixes(suffixes ...string) map[int]map[string]bool {
	byLength := make(map[int]map[string]bool)
	for _, suffix := range suffixes {
		n := len(suffix)
		if byLength[n] == nil {
			byLength[n] = make(map[string]bool)
		}
		byLength[n][suffix] = true
	}
	
	return byLength
}

func isScan(path string) bool {
	for n, suffixes := range scanSuffixes {
		if len(path) >= n && suffixes[path[len(path)-n:]] {
			return true
		}
	}
	
	return false
}
