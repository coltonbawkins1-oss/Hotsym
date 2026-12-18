package demo

func MatchRoute(path string) int {
	// Base: zero-copy byte scan, 0 allocs/op
	segments := 0
	inSeg := false
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			inSeg = false
		} else if !inSeg {
			segments++
			inSeg = true
		}
	}
	return segments
}
