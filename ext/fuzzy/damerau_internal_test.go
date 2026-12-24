package fuzzy

import (
	"math/rand/v2"
	"runtime"
	"testing"
)

// damerauFull is the textbook full-matrix optimal string alignment
// distance, the reference for the three-row version.
func damerauFull(a, b string) int64 {
	ra, rb := []rune(a), []rune(b)
	d := make([][]int, len(ra)+1)
	for i := range d {
		d[i] = make([]int, len(rb)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return int64(d[len(ra)][len(rb)])
}

func TestDamerauMatchesFullMatrix(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	word := func() string {
		b := make([]rune, r.IntN(9))
		for i := range b {
			b[i] = []rune("abcé")[r.IntN(4)]
		}
		return string(b)
	}
	for range 5000 {
		a, b := word(), word()
		if got, want := damerauLevenshtein(a, b), damerauFull(a, b); got != want {
			t.Fatalf("damerau_levenshtein(%q, %q) = %d, want %d", a, b, got, want)
		}
	}
}

// The distance needs three rows, not the full (n+1)×(m+1) matrix, which
// for two 100k-rune strings was about 80 GB.
func TestDamerauMemoryIsLinear(t *testing.T) {
	a := make([]rune, 3000)
	b := make([]rune, 3000)
	for i := range a {
		a[i], b[i] = rune('a'+i%7), rune('a'+i%5)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	damerauLevenshtein(string(a), string(b))
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("damerau_levenshtein of two 3000-rune strings allocated %d bytes, want under 1 MiB", n)
	}
}
