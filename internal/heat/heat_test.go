package heat

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// TestParseKeyRoundTrip checks a key serializes and parses back to itself,
// covering 2- and 3-token keys and the malformed-input rejection.
func TestParseKeyRoundTrip(t *testing.T) {
	cases := []NGramKey{
		{N: 2, Tok: [3]uint32{128, 256, 0}},
		{N: 3, Tok: [3]uint32{1, 2, 3}},
	}
	for _, k := range cases {
		got, err := ParseKey(k.String())
		if err != nil {
			t.Fatalf("ParseKey(%q): %v", k.String(), err)
		}
		if got != k {
			t.Fatalf("ParseKey(%q) = %v, want %v", k.String(), got, k)
		}
	}
	if _, err := ParseKey("1"); err == nil {
		t.Fatal("ParseKey accepted a 1-token key")
	}
	if _, err := ParseKey("a:b"); err == nil {
		t.Fatal("ParseKey accepted non-numeric token")
	}
}

// TestCollectorAggregation feeds a known stream of lookups and checks the
// collector sums counts and totals correctly.
func TestCollectorAggregation(t *testing.T) {
	c := NewCollector()
	a := NGramKey{N: 2, Tok: [3]uint32{1, 2, 0}}
	b := NGramKey{N: 2, Tok: [3]uint32{3, 4, 0}}
	c.Record(a)
	c.Record(a)
	c.RecordN(a, 2) // 4 total for a
	c.Record(b)     // 1 for b

	if c.Total() != 5 {
		t.Fatalf("Total = %d, want 5", c.Total())
	}
	if c.DistinctKeys() != 2 {
		t.Fatalf("DistinctKeys = %d, want 2", c.DistinctKeys())
	}
	hm := c.HeatMap()
	if len(hm.Keys) != 2 || hm.TotalLookups != 5 {
		t.Fatalf("HeatMap = %+v, want 2 keys / 5 lookups", hm)
	}
}

// TestCollectStream verifies the collector aggregates a raw lookup stream and
// skips comments and blanks, including the heat-log header.
func TestCollectStream(t *testing.T) {
	in := "# engram-tier heat-log v1\n1:2\n1:2\n3:4\n\n# trailing note\n"
	c := NewCollector()
	if err := c.CollectStream(bytes.NewBufferString(in)); err != nil {
		t.Fatal(err)
	}
	hm := c.HeatMap()
	if c.Total() != 3 {
		t.Fatalf("Total = %d, want 3", c.Total())
	}
	if len(hm.Keys) != 2 {
		t.Fatalf("distinct keys = %d, want 2", len(hm.Keys))
	}
}

// TestLoadLogHeader verifies a missing or wrong header is rejected so a stale
// log cannot silently produce an empty heat map.
func TestLoadLogHeader(t *testing.T) {
	tmp := t.TempDir() + "/bad.log"
	if err := os.WriteFile(tmp, []byte("1:2\n1:3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := NewCollector()
	if err := c.LoadLog(tmp); err == nil {
		t.Fatal("LoadLog accepted a headerless log")
	}
}

// writeLines is a tiny helper for headerless log fixtures.
func writeLines(path, s string) error { return os.WriteFile(path, []byte(s), 0o644) }

// TestLoadLogRejectsSecondHeaderAfterLookups guards the append-mode merge:
// two real-session runs writing to one heat log each emit a format header, so
// a second header after lookup lines means the log carries more than one
// session's lookups. That must fail loudly rather than silently combining the
// totals; a single header (with any trailing non-header comments) still loads.
func TestLoadLogRejectsSecondHeaderAfterLookups(t *testing.T) {
	dir := t.TempDir()

	merged := dir + "/merged.log"
	if err := writeLines(merged, HeatLogHeader+"\n1:2\n"+HeatLogHeader+"\n2:3\n"); err != nil {
		t.Fatal(err)
	}
	c := NewCollector()
	err := c.LoadLog(merged)
	if err == nil {
		t.Fatal("LoadLog accepted a second format header after lookup lines")
	}
	if !strings.Contains(err.Error(), "second") {
		t.Fatalf("error = %v, want it to name the second header", err)
	}

	single := dir + "/single.log"
	if err := writeLines(single, HeatLogHeader+"\n1:2\n2:3\n# trailing note\n"); err != nil {
		t.Fatal(err)
	}
	c = NewCollector()
	if err := c.LoadLog(single); err != nil {
		t.Fatalf("LoadLog rejected a single-header log with a trailing comment: %v", err)
	}
	if c.Total() != 2 {
		t.Fatalf("Total = %d, want 2", c.Total())
	}

	// Two headers before any lookup (a fresh header-only file followed by a
	// probe writing its own header) are still valid.
	leading := dir + "/leading.log"
	if err := writeLines(leading, HeatLogHeader+"\n"+HeatLogHeader+"\n1:2\n"); err != nil {
		t.Fatal(err)
	}
	c = NewCollector()
	if err := c.LoadLog(leading); err != nil {
		t.Fatalf("LoadLog rejected two consecutive leading headers: %v", err)
	}
	if c.Total() != 1 {
		t.Fatalf("Total = %d, want 1", c.Total())
	}
}

// TestSortDescending checks Sort reorders by descending count, ties stable.
func TestSortDescending(t *testing.T) {
	h := HeatMap{
		Keys: []NGramKey{
			{N: 2, Tok: [3]uint32{1, 1, 0}},
			{N: 2, Tok: [3]uint32{2, 2, 0}},
			{N: 2, Tok: [3]uint32{3, 3, 0}},
		},
		Counts:       []uint64{3, 5, 1},
		TotalLookups: 9,
	}
	s := h.Sort()
	want := []uint64{5, 3, 1}
	for i, c := range s.Counts {
		if c != want[i] {
			t.Fatalf("Count[%d] = %d, want %d", i, c, want[i])
		}
	}
	if s.TotalLookups != 9 {
		t.Fatalf("TotalLookups = %d, want 9", s.TotalLookups)
	}
}

// TestWorkingSet verifies the smallest-hot-set computation at a coverage
// threshold, including the byte size scaling.
func TestWorkingSet(t *testing.T) {
	// 4 keys: counts 5,3,1,1 = total 10. 90% coverage needs 5+3+1 = 9 (3 keys).
	h := HeatMap{
		Keys: []NGramKey{
			{N: 2, Tok: [3]uint32{1, 1, 0}},
			{N: 2, Tok: [3]uint32{2, 2, 0}},
			{N: 2, Tok: [3]uint32{3, 3, 0}},
			{N: 2, Tok: [3]uint32{4, 4, 0}},
		},
		Counts:       []uint64{5, 3, 1, 1},
		TotalLookups: 10,
	}
	keyCount, keyFrac, byteSize := h.WorkingSet(0.9, 8)
	if keyCount != 3 {
		t.Fatalf("keyCount = %d, want 3", keyCount)
	}
	if keyFrac != 0.75 {
		t.Fatalf("keyFraction = %f, want 0.75", keyFrac)
	}
	if byteSize != 24 {
		t.Fatalf("byteSize = %f, want 24", byteSize)
	}
	// 100% coverage needs all keys.
	if kc, _, _ := h.WorkingSet(1.0, 8); kc != 4 {
		t.Fatalf("100%% coverage keyCount = %d, want 4", kc)
	}
}

// TestColdRegionBytes checks the offloadable bytes accounting.
func TestColdRegionBytes(t *testing.T) {
	h := HeatMap{
		Keys:         []NGramKey{{N: 2, Tok: [3]uint32{1, 1, 0}}},
		Counts:       []uint64{10},
		TotalLookups: 10,
	}
	// 1 hot key at 8 bytes; table 100 bytes → 92 cold.
	cold := h.ColdRegionBytes(1.0, 100, 8)
	if cold != 92 {
		t.Fatalf("cold = %f, want 92", cold)
	}
	// If the hot set exceeds the table, cold is clamped to 0.
	cold = h.ColdRegionBytes(1.0, 1, 8)
	if cold != 0 {
		t.Fatalf("cold = %f, want 0 (clamped)", cold)
	}
}

// TestSparse verifies the falsification gate: top-threshold coverage test.
func TestSparse(t *testing.T) {
	// 10 keys; hottest 1 (10%) covers 9/18 = 50%; hottest 2 (20%) cover
	// 10/18 = 55.6%. Total lookups 18.
	h := HeatMap{
		Keys:         makeKeys(10),
		Counts:       []uint64{9, 1, 1, 1, 1, 1, 1, 1, 1, 1},
		TotalLookups: 18,
	}
	if h.Sparse(0.10, 0.80) {
		t.Fatal("Sparse true, want false (top 10% covers 50% < 80%)")
	}
	// Hottest 2 keys (20%) cover 10/18 ≈ 55.6% — still under 80%.
	if h.Sparse(0.20, 0.80) {
		t.Fatal("Sparse true, want false (top 20% covers 55.6% < 80%)")
	}
	// Lower the bar: top 10% covers 50% >= 50% → true.
	if !h.Sparse(0.10, 0.50) {
		t.Fatal("Sparse false, want true (top 10% covers 50% >= 50%)")
	}
}

func makeKeys(n int) []NGramKey {
	ks := make([]NGramKey, n)
	for i := range ks {
		ks[i] = NGramKey{N: 2, Tok: [3]uint32{uint32(i), uint32(i + 1), 0}}
	}
	return ks
}

// TestFormatGB checks the human byte rendering.
func TestFormatGB(t *testing.T) {
	got := FormatGB(3 * (1 << 30))
	if !strings.HasPrefix(got, "3.0 GiB") {
		t.Fatalf("FormatGB(3GiB) = %q, want 3.0 GiB", got)
	}
	if FormatGB(0) != "0.0 GiB" {
		t.Fatalf("FormatGB(0) = %q", FormatGB(0))
	}
}

// TestSparseThresholdMatchesSampledCurve pins the definition of "top X% of
// keys" to one rule. SampleCurve reports the smallest prefix whose KeyFraction
// reaches the threshold (ceil); Sparse must test that same prefix, otherwise
// the report can print "top 10.5% -> 82.5%" and declare NOT SPARSE on the next
// line. 19 keys x 10% = 1.9 -> the 2-key prefix (10.5%), which covers
// 80/97 = 82.5% here.
func TestSparseThresholdMatchesSampledCurve(t *testing.T) {
	counts := make([]uint64, 19)
	counts[0], counts[1] = 40, 40
	for i := 2; i < len(counts); i++ {
		counts[i] = 1
	}
	h := HeatMap{Keys: makeKeys(len(counts)), Counts: counts, TotalLookups: 97}

	curve := h.Sort().SampleCurve([]float64{0.10})
	if len(curve) != 1 {
		t.Fatalf("SampleCurve(0.10) returned %d points, want 1", len(curve))
	}
	top := curve[0]
	if top.HotKeys != 2 {
		t.Fatalf("SampleCurve(0.10).HotKeys = %d, want 2 (10.5%% of 19 keys)", top.HotKeys)
	}
	if top.LookupFraction < 0.80 {
		t.Fatalf("SampleCurve(0.10) covers %.3f, want >= 0.80 so the gate must hold", top.LookupFraction)
	}
	if !h.Sparse(0.10, 0.80) {
		t.Fatalf("Sparse(0.10, 0.80) = false while the sampled top-%d row covers %.1f%% — verdict disagrees with the printed curve",
			top.HotKeys, top.LookupFraction*100)
	}
}

// TestSparseStillFalsifiesDenseTables keeps the gate honest in the other
// direction: when even the ceil-sized prefix misses the bar, the verdict must
// stay false.
func TestSparseStillFalsifiesDenseTables(t *testing.T) {
	counts := make([]uint64, 19)
	for i := range counts {
		counts[i] = 1
	}
	h := HeatMap{Keys: makeKeys(len(counts)), Counts: counts, TotalLookups: 19}
	if h.Sparse(0.10, 0.80) {
		t.Fatal("Sparse true for a uniform 19-key table, want false")
	}
}

// TestWorkingSetCoverageRoundsUp pins the coverage target to ceil so a set
// labelled "@95% coverage" never covers less than 95%: 0.95 of 10 lookups is
// 9.5, which must select the prefix reaching 10 lookups rather than stopping
// at 9 (90%).
func TestWorkingSetCoverageRoundsUp(t *testing.T) {
	// 10 lookups: counts 6,3,1. The first two keys cover 9/10 = 90%;
	// 95% needs all three keys.
	h := HeatMap{
		Keys:         makeKeys(3),
		Counts:       []uint64{6, 3, 1},
		TotalLookups: 10,
	}
	kc, frac, bytes := h.WorkingSet(0.95, 16)
	if kc != 3 || frac != 1.0 || bytes != 48 {
		t.Fatalf("WorkingSet(0.95) = %d keys, frac %f, %f bytes; want 3 keys, 1.0, 48", kc, frac, bytes)
	}
	// Control: 90% is an exact boundary and still selects the two keys.
	kc, _, bytes = h.WorkingSet(0.90, 16)
	if kc != 2 || bytes != 32 {
		t.Fatalf("WorkingSet(0.90) = %d keys, %f bytes; want 2 keys, 32", kc, bytes)
	}

	// 9/10 = 90% from the hottest key alone; 95% needs both keys.
	h = HeatMap{
		Keys:         makeKeys(2),
		Counts:       []uint64{9, 1},
		TotalLookups: 10,
	}
	if kc, _, bytes = h.WorkingSet(0.95, 16); kc != 2 || bytes != 32 {
		t.Fatalf("WorkingSet(0.95) on 9+1 = %d keys, %f bytes; want 2 keys, 32", kc, bytes)
	}
	if kc, _, bytes = h.WorkingSet(0.90, 16); kc != 1 || bytes != 16 {
		t.Fatalf("WorkingSet(0.90) on 9+1 = %d keys, %f bytes; want 1 key, 16", kc, bytes)
	}

	// 0.58*100 is 57.99999999999999 in float64; the prefix must still reach
	// 58 lookups, not 57.
	h = HeatMap{
		Keys:         makeKeys(2),
		Counts:       []uint64{57, 43},
		TotalLookups: 100,
	}
	if kc, _, _ = h.WorkingSet(0.58, 8); kc != 2 {
		t.Fatalf("WorkingSet(0.58) on 57+43 = %d keys, want 2 (target 58, not 57)", kc)
	}
}

// TestHotSetCoverageRoundsUp checks HotSet selects the same ceil-rounded
// prefix WorkingSet reports, so the cold-tier runtime and the report agree.
func TestHotSetCoverageRoundsUp(t *testing.T) {
	h := HeatMap{
		Keys:         makeKeys(3),
		Counts:       []uint64{6, 3, 1},
		TotalLookups: 10,
	}
	if got := h.HotSet(0.95); len(got) != 3 {
		t.Fatalf("HotSet(0.95) = %d keys, want 3", len(got))
	}
	if got := h.HotSet(0.90); len(got) != 2 {
		t.Fatalf("HotSet(0.90) = %d keys, want 2", len(got))
	}

	h = HeatMap{
		Keys:         makeKeys(2),
		Counts:       []uint64{9, 1},
		TotalLookups: 10,
	}
	if got := h.HotSet(0.95); len(got) != 2 {
		t.Fatalf("HotSet(0.95) on 9+1 = %d keys, want 2", len(got))
	}
	if got := h.HotSet(0.90); len(got) != 1 {
		t.Fatalf("HotSet(0.90) on 9+1 = %d keys, want 1", len(got))
	}

	h = HeatMap{
		Keys:         makeKeys(2),
		Counts:       []uint64{57, 43},
		TotalLookups: 100,
	}
	if got := h.HotSet(0.58); len(got) != 2 {
		t.Fatalf("HotSet(0.58) on 57+43 = %d keys, want 2 (target 58, not 57)", len(got))
	}
}
