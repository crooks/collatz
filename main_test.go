package main

import (
	"bytes"
	"context"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func bigInt(t *testing.T, s string) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		t.Fatalf("bad integer %q", s)
	}
	return n
}

// naiveSteps counts the steps from n to 1, one step at a time.
func naiveSteps(n uint64) uint64 {
	var steps uint64
	for ; n != 1; steps++ {
		if n%2 == 0 {
			n /= 2
		} else {
			n = 3*n + 1
		}
	}
	return steps
}

// --- tester ---

func TestTesterKnownStoppingTimes(t *testing.T) {
	// With origin == n and bound == 1 nothing but 1 counts as verified, so
	// these are the published total stopping times.
	for n, want := range map[int64]uint64{
		1: 0, 2: 1, 3: 7, 7: 16, 27: 111, 97: 118, 871: 178, 6171: 261, 837799: 524,
	} {
		b := big.NewInt(n)
		steps, ok := newTester(b, big.NewInt(1), 1000).test(b)
		if !ok || steps != want {
			t.Errorf("test(%d) = %d, %v; want %d, true", n, steps, ok, want)
		}
	}
}

func TestTesterMatchesNaive(t *testing.T) {
	// The tester is reused throughout, so this also catches stale scratch space.
	tr := newTester(big.NewInt(1_000_000), big.NewInt(1), 10_000)
	for i := uint64(1); i <= 5000; i++ {
		steps, ok := tr.test(new(big.Int).SetUint64(i))
		if want := naiveSteps(i); !ok || steps != want {
			t.Fatalf("test(%d) = %d, %v; want %d, true", i, steps, ok, want)
		}
	}
}

func TestTesterEarlyExit(t *testing.T) {
	tests := []struct {
		name             string
		n, origin, bound int64
		want             uint64
	}{
		{"n equal to bound", 27, 27, 27, 0},
		{"n below bound", 5, 5, 27, 0},
		{"trajectory falls to bound", 7, 7, 5, 11},              // ... 40 20 10 5
		{"trajectory reaches tested range", 5, 3, 1, 3},         // 5 16 8 4
		{"bound reached part-way through halvings", 5, 5, 4, 3}, // 5 16 8 4
		{"trajectory reaches origin exactly", 9, 7, 1, 3},       // 9 28 14 7
		{"value below origin is not yet verified", 9, 8, 1, 16}, // passes 7, continues to 8
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTester(big.NewInt(tt.origin), big.NewInt(tt.bound), 1000)
			steps, ok := tr.test(big.NewInt(tt.n))
			if !ok || steps != tt.want {
				t.Errorf("got %d, %v; want %d, true", steps, ok, tt.want)
			}
		})
	}
}

func TestTesterEarlyExitMatchesNaive(t *testing.T) {
	const maxSteps = 60 // low enough that some numbers are left unresolved
	naive := func(n, origin, bound uint64) (uint64, bool) {
		x := n
		for steps := uint64(0); ; steps++ {
			if x <= bound || (x >= origin && x < n) {
				return steps, true
			}
			if steps == maxSteps {
				return steps, false
			}
			if x%2 == 0 {
				x /= 2
			} else {
				x = 3*x + 1
			}
		}
	}
	for _, bound := range []uint64{1, 4, 20, 100} {
		for _, origin := range []uint64{1, 3, 50, 256, 1000} {
			tr := newTester(new(big.Int).SetUint64(origin), new(big.Int).SetUint64(bound), maxSteps)
			for n := origin; n < origin+1000; n++ {
				steps, ok := tr.test(new(big.Int).SetUint64(n))
				wantSteps, wantOK := naive(n, origin, bound)
				if steps != wantSteps || ok != wantOK {
					t.Fatalf("n=%d origin=%d bound=%d: got %d, %v; want %d, %v",
						n, origin, bound, steps, ok, wantSteps, wantOK)
				}
			}
		}
	}
}

func TestTesterStepLimit(t *testing.T) {
	n := big.NewInt(27) // needs 111 steps
	if steps, ok := newTester(n, big.NewInt(1), 111).test(n); !ok || steps != 111 {
		t.Errorf("limit 111: got %d, %v; want 111, true", steps, ok)
	}
	if _, ok := newTester(n, big.NewInt(1), 50).test(n); ok {
		t.Error("limit 50: 27 reported as resolved")
	}
}

func TestTesterBeyondUint64(t *testing.T) {
	n := new(big.Int).Lsh(big.NewInt(1), 200)
	steps, ok := newTester(n, big.NewInt(1), 1000).test(n)
	if !ok || steps != 200 {
		t.Errorf("test(2^200) = %d, %v; want 200, true", steps, ok)
	}
}

func TestTesterDoesNotModifyInputs(t *testing.T) {
	n, origin, bound := big.NewInt(27), big.NewInt(20), big.NewInt(1)
	newTester(origin, bound, 1000).test(n)
	if n.Int64() != 27 || origin.Int64() != 20 || bound.Int64() != 1 {
		t.Errorf("inputs changed: n=%s origin=%s bound=%s", n, origin, bound)
	}
}

func TestTestBlock(t *testing.T) {
	start := big.NewInt(25)
	// Origin is above the block, so each number runs all the way to 1.
	r := newTester(big.NewInt(1_000_000), big.NewInt(1), 1000).testBlock(job{idx: 3, start: start, size: 5})
	if r.idx != 3 || r.size != 5 || r.end.Int64() != 29 {
		t.Errorf("got idx=%d size=%d end=%s; want 3, 5, 29", r.idx, r.size, r.end)
	}
	if r.maxSteps != 111 || r.maxStepsNumber != "27" {
		t.Errorf("max = %d at %s; want 111 at 27", r.maxSteps, r.maxStepsNumber)
	}
	if len(r.suspects) != 0 {
		t.Errorf("unexpected suspects %v", r.suspects)
	}
	if start.Int64() != 25 {
		t.Errorf("job start modified to %s", start)
	}
}

func TestTestBlockSuspects(t *testing.T) {
	// Of 25..29 only 27 needs more than 50 steps.
	r := newTester(big.NewInt(1_000_000), big.NewInt(1), 50).testBlock(job{start: big.NewInt(25), size: 5})
	if want := []string{"27"}; !reflect.DeepEqual(r.suspects, want) {
		t.Errorf("suspects = %v; want %v", r.suspects, want)
	}
}

// --- dispatch ---

func TestDispatchBlocks(t *testing.T) {
	tests := []struct {
		name             string
		blockSize, count uint64
		want             []uint64
	}{
		{"short final block", 4, 10, []uint64{4, 4, 2}},
		{"exact multiple", 5, 10, []uint64{5, 5}},
		{"count below block size", 100, 3, []uint64{3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobs := make(chan job)
			go dispatch(t.Context(), jobs, big.NewInt(100), tt.blockSize, tt.count)
			var sizes []uint64
			next := uint64(100)
			for j := range jobs {
				if j.idx != uint64(len(sizes)) || j.start.Uint64() != next {
					t.Errorf("job idx=%d start=%s; want %d, %d", j.idx, j.start, len(sizes), next)
				}
				sizes = append(sizes, j.size)
				next += j.size
			}
			if !reflect.DeepEqual(sizes, tt.want) {
				t.Errorf("sizes = %v; want %v", sizes, tt.want)
			}
		})
	}
}

func TestDispatchUnlimitedStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	jobs := make(chan job)
	done := make(chan struct{})
	go func() {
		dispatch(ctx, jobs, big.NewInt(1), 1, 0)
		close(done)
	}()
	for range 100 {
		<-jobs
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch did not stop after cancellation")
	}
}

// --- progress ---

func TestProgressOutOfOrder(t *testing.T) {
	st := &State{Origin: "1", LastTested: "0"}
	p, err := newProgress(st)
	if err != nil {
		t.Fatal(err)
	}
	block := func(idx uint64, end int64, steps uint64, num string, suspects ...string) result {
		return result{idx: idx, size: 10, end: big.NewInt(end), maxSteps: steps, maxStepsNumber: num, suspects: suspects}
	}
	check := func(last string, tested, maxSteps uint64) {
		t.Helper()
		if st.LastTested != last || st.Tested != tested || st.MaxSteps != maxSteps {
			t.Errorf("last=%s tested=%d max=%d; want %s, %d, %d",
				st.LastTested, st.Tested, st.MaxSteps, last, tested, maxSteps)
		}
	}

	// Blocks 2 and 1 must not count until block 0 arrives.
	if got := p.add(block(2, 30, 7, "25", "22")); got != nil {
		t.Errorf("suspects reported early: %v", got)
	}
	p.add(block(1, 20, 9, "15", "12"))
	check("0", 0, 0)

	got := p.add(block(0, 10, 5, "3"))
	check("30", 30, 9)
	want := []string{"12", "22"}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(st.Suspects, want) {
		t.Errorf("suspects = %v, state %v; want %v", got, st.Suspects, want)
	}
	if st.MaxStepsNumber != "15" {
		t.Errorf("MaxStepsNumber = %s; want 15", st.MaxStepsNumber)
	}
	if len(p.pending) != 0 {
		t.Errorf("%d blocks still pending", len(p.pending))
	}
}

// --- state file ---

func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	want := &State{
		Origin: "1000000000000000000000000", LastTested: "1000000000000000000000099",
		Tested: 100, MaxSteps: 42, MaxStepsNumber: "1000000000000000000000007",
		Suspects: []string{"1000000000000000000000003"}, Updated: "2026-01-02T03:04:05Z",
	}
	// Save twice to cover replacing an existing file.
	for _, st := range []*State{{Origin: "1", LastTested: "0"}, want} {
		if err := saveState(path, st); err != nil {
			t.Fatal(err)
		}
	}
	got, err := loadOrInit(path, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v; want %+v", got, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("temporary files left behind: %v", entries)
	}
}

func TestSaveStateMissingDirectory(t *testing.T) {
	if err := saveState(filepath.Join(t.TempDir(), "missing", "state.json"), &State{}); err == nil {
		t.Error("expected an error")
	}
}

func TestLoadOrInit(t *testing.T) {
	const saved = `{"origin":"10","last_tested":"19","tested":10}`
	tests := []struct {
		name       string
		file       string // "" = no state file
		start      string
		restart    bool
		wantOrigin string
		wantLast   string
		wantErr    string
	}{
		{name: "first run", start: "100", wantOrigin: "100", wantLast: "99"},
		{name: "start at one", start: "1", wantOrigin: "1", wantLast: "0"},
		{name: "resume", file: saved, wantOrigin: "10", wantLast: "19"},
		{name: "resume ignores start", file: saved, start: "500", wantOrigin: "10", wantLast: "19"},
		{name: "restart ignores file", file: saved, start: "500", restart: true, wantOrigin: "500", wantLast: "499"},
		{name: "restart ignores corrupt file", file: "{", start: "5", restart: true, wantOrigin: "5", wantLast: "4"},
		{name: "no file or start", wantErr: "no state file"},
		{name: "zero start", start: "0", wantErr: "positive integer"},
		{name: "negative start", start: "-5", wantErr: "positive integer"},
		{name: "non-numeric start", start: "abc", wantErr: "positive integer"},
		{name: "corrupt file", file: "{", wantErr: "corrupt"},
		{name: "bad last_tested", file: `{"origin":"10","last_tested":"x"}`, wantErr: "invalid last_tested"},
		{name: "bad origin", file: `{"origin":"","last_tested":"19"}`, wantErr: "invalid origin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if tt.file != "" {
				if err := os.WriteFile(path, []byte(tt.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			st, err := loadOrInit(path, tt.start, tt.restart)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v; want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if st.Origin != tt.wantOrigin || st.LastTested != tt.wantLast {
				t.Errorf("origin=%s last=%s; want %s, %s", st.Origin, st.LastTested, tt.wantOrigin, tt.wantLast)
			}
		})
	}
}

// --- run ---

func testConfig(t *testing.T) config {
	t.Helper()
	return config{
		stateFile: filepath.Join(t.TempDir(), "state.json"),
		bound:     big.NewInt(1), maxSteps: 10_000,
		saveEvery: time.Hour, reportEvery: time.Hour,
		workers: 4, blockSize: 7,
	}
}

// runFrom runs cfg from start, or from its state file if start is empty, and
// returns the state read back from disk.
func runFrom(t *testing.T, ctx context.Context, cfg config, start string) *State {
	t.Helper()
	st, err := loadOrInit(cfg.stateFile, start, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, cfg, st, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	saved, err := loadOrInit(cfg.stateFile, "", false)
	if err != nil {
		t.Fatal(err)
	}
	saved.Updated = "" // varies between runs
	return saved
}

func TestRunSameResultForAnyParallelism(t *testing.T) {
	const start = "1000000000000000000000000"
	cfg := testConfig(t)
	cfg.count, cfg.workers, cfg.blockSize = 1000, 1, 1000
	want := runFrom(t, t.Context(), cfg, start)
	if want.Tested != 1000 || want.LastTested != "1000000000000000000000999" || len(want.Suspects) != 0 {
		t.Fatalf("unexpected state %+v", want)
	}
	for _, c := range []struct {
		workers int
		block   uint64
	}{{8, 1}, {4, 7}, {3, 5000}, {0, 0}} {
		cfg := testConfig(t)
		cfg.count, cfg.workers, cfg.blockSize = 1000, c.workers, c.block
		if got := runFrom(t, t.Context(), cfg, start); !reflect.DeepEqual(got, want) {
			t.Errorf("workers=%d block=%d: got %+v; want %+v", c.workers, c.block, got, want)
		}
	}
}

func TestRunResumeMatchesSingleRun(t *testing.T) {
	cfg := testConfig(t)
	cfg.count = 500
	want := runFrom(t, t.Context(), cfg, "1000")

	cfg = testConfig(t)
	cfg.count = 123
	runFrom(t, t.Context(), cfg, "1000")
	cfg.count = 377
	if got := runFrom(t, t.Context(), cfg, ""); !reflect.DeepEqual(got, want) {
		t.Errorf("resumed: %+v; want %+v", got, want)
	}
}

func TestRunRecordsSuspects(t *testing.T) {
	cfg := testConfig(t)
	cfg.count, cfg.maxSteps = 1, 50
	st := &State{Origin: "27", LastTested: "26"}
	var out bytes.Buffer
	if err := run(t.Context(), cfg, st, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(st.Suspects, []string{"27"}) {
		t.Errorf("suspects = %v; want [27]", st.Suspects)
	}
	if !strings.Contains(out.String(), "27 did not resolve within 50 steps") {
		t.Errorf("suspect not reported in output:\n%s", &out)
	}
}

// cancelOnProgress cancels a run once it prints its first progress line.
type cancelOnProgress struct{ cancel context.CancelFunc }

func (c cancelOnProgress) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("Tested up to")) {
		c.cancel()
	}
	return len(b), nil
}

func TestRunCancelSavesContiguousProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := testConfig(t) // count 0: runs until cancelled
	cfg.reportEvery = 5 * time.Millisecond
	st := &State{Origin: "1000", LastTested: "999"}
	if err := run(ctx, cfg, st, cancelOnProgress{cancel}); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("run ended with ctx.Err() = %v; want Canceled", ctx.Err())
	}
	saved, err := loadOrInit(cfg.stateFile, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved, st) {
		t.Errorf("saved %+v; want %+v", saved, st)
	}
	if got, want := bigInt(t, saved.LastTested).Uint64(), 999+saved.Tested; got != want {
		t.Errorf("last_tested = %d; want %d for %d tested", got, want, saved.Tested)
	}
}

func TestRunErrors(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*config, *State)
	}{
		{"zero save interval", func(c *config, _ *State) { c.saveEvery = 0 }},
		{"zero report interval", func(c *config, _ *State) { c.reportEvery = 0 }},
		{"invalid origin", func(_ *config, s *State) { s.Origin = "x" }},
		{"invalid last_tested", func(_ *config, s *State) { s.LastTested = "x" }},
		{"final save fails", func(c *config, _ *State) {
			c.stateFile = filepath.Join(filepath.Dir(c.stateFile), "missing", "state.json")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.count = 10
			st := &State{Origin: "10", LastTested: "9"}
			tt.modify(&cfg, st)
			if err := run(t.Context(), cfg, st, &bytes.Buffer{}); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func BenchmarkTest(b *testing.B) {
	origin, _ := new(big.Int).SetString("1000000000000000000000000", 10)
	bound := new(big.Int).Lsh(big.NewInt(1), 68)
	tr := newTester(origin, bound, 100_000_000)
	n, one := new(big.Int).Set(origin), big.NewInt(1)
	for b.Loop() {
		tr.test(n)
		n.Add(n, one)
	}
}
