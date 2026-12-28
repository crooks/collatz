// Command collatz tests consecutive integers against the Collatz conjecture.
//
// It uses arbitrary-precision integers (math/big), so starting points of any
// size are supported. Progress is checkpointed to a state file, so the program
// can be stopped (Ctrl+C) and later resumed from where it left off.
//
// Usage:
//
//	collatz -start 1000000000000000000000000   # first run
//	collatz                                     # resume from state file
//	collatz -start 5 -restart                   # discard state, start again
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
)

// State is what gets persisted between runs.
type State struct {
	// Origin is the number this sequence of runs started from.
	Origin string `json:"origin"`
	// LastTested is the highest number that has been fully verified.
	LastTested string `json:"last_tested"`
	// Tested is the count of numbers verified across all runs.
	Tested uint64 `json:"tested"`
	// MaxSteps is the longest stopping time (steps until the trajectory reaches
	// an already-verified number) seen so far, and the
	// number that produced it.
	MaxSteps       uint64 `json:"max_steps"`
	MaxStepsNumber string `json:"max_steps_number"`
	// Suspects are numbers that hit the step limit without being resolved.
	Suspects []string `json:"suspects,omitempty"`
	Updated  string   `json:"updated"`
}

func main() {
	startFlag := flag.String("start", "", "number to start testing from (required on first run)")
	stateFile := flag.String("state", "collatz_state.json", "file used to save and resume progress")
	restart := flag.Bool("restart", false, "ignore any existing state file and begin again at -start")
	count := flag.Uint64("count", 0, "stop after testing this many numbers (0 = run forever)")
	boundFlag := flag.String("verified-bound", "295147905179352825856",
		"numbers <= this are treated as already verified (default 2^68, the published verification limit); use 1 to trust nothing")
	maxSteps := flag.Uint64("max-steps", 100_000_000, "flag a number as a suspect if it is unresolved after this many steps")
	saveEvery := flag.Duration("save-every", 10*time.Second, "how often to checkpoint progress")
	reportEvery := flag.Duration("report-every", 5*time.Second, "how often to print progress")
	workers := flag.Int("workers", runtime.NumCPU(), "number of CPU cores to use")
	blockSize := flag.Uint64("block", 10000, "how many consecutive numbers each worker takes at a time")
	flag.Parse()

	bound, ok := new(big.Int).SetString(*boundFlag, 10)
	if !ok || bound.Sign() < 1 {
		log.Fatalf("invalid -verified-bound %q", *boundFlag)
	}

	st, err := loadOrInit(*stateFile, *startFlag, *restart)
	if err != nil {
		log.Fatal(err)
	}

	// Ctrl+C / SIGTERM cancels ctx: no new blocks are handed out, blocks
	// already in progress are finished, then progress is saved.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	cfg := config{
		stateFile:   *stateFile,
		bound:       bound,
		count:       *count,
		maxSteps:    *maxSteps,
		saveEvery:   *saveEvery,
		reportEvery: *reportEvery,
		workers:     *workers,
		blockSize:   *blockSize,
	}
	if err := run(ctx, cfg, st, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// config holds the settings for a run.
type config struct {
	stateFile   string
	bound       *big.Int // numbers <= bound are treated as already verified
	count       uint64   // stop after this many numbers (0 = run until cancelled)
	maxSteps    uint64
	saveEvery   time.Duration
	reportEvery time.Duration
	workers     int    // values below 1 are treated as 1
	blockSize   uint64 // values below 1 are treated as 1
}

// run tests numbers from st.LastTested+1 onwards until cfg.count numbers have
// been tested or ctx is cancelled. It updates st as it goes, checkpoints it to
// cfg.stateFile, and writes progress messages to out.
func run(ctx context.Context, cfg config, st *State, out io.Writer) error {
	if cfg.saveEvery <= 0 || cfg.reportEvery <= 0 {
		return errors.New("-save-every and -report-every must be greater than zero")
	}
	cfg.workers = max(cfg.workers, 1)
	cfg.blockSize = max(cfg.blockSize, 1)

	origin, ok := new(big.Int).SetString(st.Origin, 10)
	if !ok {
		return fmt.Errorf("invalid origin %q", st.Origin)
	}
	p, err := newProgress(st)
	if err != nil {
		return err
	}
	n := new(big.Int).Add(p.last, big.NewInt(1))
	fmt.Fprintf(out, "Origin: %s\nResuming at: %s\nState file: %s\n", st.Origin, n, cfg.stateFile)
	fmt.Fprintf(out, "Workers: %d, block size: %d\n", cfg.workers, cfg.blockSize)

	jobs := make(chan job)
	results := make(chan result, cfg.workers*2)

	go dispatch(ctx, jobs, n, cfg.blockSize, cfg.count)

	var wg sync.WaitGroup
	for range cfg.workers {
		wg.Go(func() {
			t := newTester(origin, cfg.bound, cfg.maxSteps)
			for j := range jobs {
				results <- t.testBlock(j)
			}
		})
	}
	go func() { wg.Wait(); close(results) }()

	started := time.Now()
	saveTick := time.NewTicker(cfg.saveEvery)
	reportTick := time.NewTicker(cfg.reportEvery)
	defer saveTick.Stop()
	defer reportTick.Stop()

	save := func() error {
		st.Updated = time.Now().Format(time.RFC3339)
		return saveState(cfg.stateFile, st)
	}

	for {
		select {
		case r, ok := <-results:
			if !ok {
				if err := save(); err != nil {
					return fmt.Errorf("could not save final state (highest number tested: %s): %w", p.last, err)
				}
				if ctx.Err() != nil {
					fmt.Fprintf(out, "\nStopped. Highest number tested: %s (saved to %s)\n", p.last, cfg.stateFile)
				} else {
					fmt.Fprintf(out, "\nTested %d numbers. Highest number tested: %s\n", p.sessionTested, p.last)
				}
				return nil
			}
			for _, s := range p.add(r) {
				fmt.Fprintf(out, "\n*** %s did not resolve within %d steps - recorded as a suspect ***\n", s, cfg.maxSteps)
			}
		case <-reportTick.C:
			rate := float64(p.sessionTested) / time.Since(started).Seconds()
			fmt.Fprintf(out, "\rTested up to %s  (%d this session, %.0f/s, longest stopping time: %d steps)   ",
				p.last, p.sessionTested, rate, st.MaxSteps)
		case <-saveTick.C:
			if err := save(); err != nil {
				log.Printf("warning: could not save state: %v", err)
			}
		}
	}
}

// dispatch hands out consecutive blocks beginning at start, then closes jobs.
// It stops after count numbers (0 = unlimited) or when ctx is cancelled.
func dispatch(ctx context.Context, jobs chan<- job, start *big.Int, blockSize, count uint64) {
	defer close(jobs)
	next := new(big.Int).Set(start)
	remaining := count
	for idx := uint64(0); ; idx++ {
		size := blockSize
		if count > 0 {
			if remaining == 0 {
				return
			}
			size = min(size, remaining)
			remaining -= size
		}
		j := job{idx: idx, start: new(big.Int).Set(next), size: size}
		select {
		case jobs <- j:
		case <-ctx.Done():
			return
		}
		next.Add(next, new(big.Int).SetUint64(size))
	}
}

// progress merges block results into a State. Blocks can finish out of order,
// so they are held until every earlier block is done. Only that unbroken run
// of finished blocks is counted as tested, which keeps resuming safe.
type progress struct {
	st            *State
	last          *big.Int // highest number in the unbroken run
	pending       map[uint64]result
	nextIdx       uint64
	sessionTested uint64
}

func newProgress(st *State) (*progress, error) {
	last, ok := new(big.Int).SetString(st.LastTested, 10)
	if !ok {
		return nil, fmt.Errorf("invalid last_tested %q", st.LastTested)
	}
	return &progress{st: st, last: last, pending: map[uint64]result{}}, nil
}

// add records a finished block, merges every block that is now contiguous,
// and returns the suspects found in the blocks it merged.
func (p *progress) add(r result) []string {
	p.pending[r.idx] = r
	var suspects []string
	for {
		r, ok := p.pending[p.nextIdx]
		if !ok {
			break
		}
		delete(p.pending, p.nextIdx)
		p.nextIdx++
		suspects = append(suspects, r.suspects...)
		if r.maxSteps > p.st.MaxSteps {
			p.st.MaxSteps = r.maxSteps
			p.st.MaxStepsNumber = r.maxStepsNumber
		}
		p.last.Set(r.end)
		p.st.Tested += r.size
		p.sessionTested += r.size
	}
	p.st.LastTested = p.last.String()
	p.st.Suspects = append(p.st.Suspects, suspects...)
	return suspects
}

// job is a block of consecutive numbers: start, start+1, ..., start+size-1.
type job struct {
	idx   uint64
	start *big.Int
	size  uint64
}

type result struct {
	idx            uint64
	size           uint64
	end            *big.Int // last number in the block
	maxSteps       uint64
	maxStepsNumber string
	suspects       []string
}

func (t *tester) testBlock(j job) result {
	r := result{idx: j.idx, size: j.size}
	n := new(big.Int).Set(j.start)
	for i := uint64(0); i < j.size; i++ {
		if i > 0 {
			n.Add(n, t.one)
		}
		steps, resolved := t.test(n)
		if !resolved {
			r.suspects = append(r.suspects, n.String())
		}
		if steps > r.maxSteps {
			r.maxSteps = steps
			r.maxStepsNumber = n.String()
		}
	}
	r.end = n
	return r
}

// tester holds reusable big.Int scratch space so testing doesn't allocate.
type tester struct {
	origin, bound *big.Int
	maxSteps      uint64
	x, tmp, one   *big.Int
}

func newTester(origin, bound *big.Int, maxSteps uint64) *tester {
	return &tester{origin: origin, bound: bound, maxSteps: maxSteps, x: new(big.Int), tmp: new(big.Int), one: big.NewInt(1)}
}

// test follows the Collatz trajectory of n until it reaches a value that is
// already known to reach 1. It returns the number of steps taken and whether
// the number was resolved within the step limit.
//
// A value v is known to reach 1 if:
//   - v <= bound (previously verified by others, or v == 1), or
//   - origin <= v < n (tested by this program; with several workers some of
//     these may still be in progress, but the run as a whole covers every
//     number in that range, so the conclusion holds once all blocks finish).
//
// Steps count each 3x+1 and each halving as one step.
func (t *tester) test(n *big.Int) (uint64, bool) {
	x := t.x.Set(n)
	nBits, boundBits := n.BitLen(), t.bound.BitLen()
	var steps uint64
	for {
		if x.Cmp(t.bound) <= 0 {
			return steps, true
		}
		// No value above next (and below x) is verified: nothing from n up is,
		// and nothing between bound and origin is.
		next, nextBits := n, nBits
		if x.Cmp(n) < 0 {
			if x.Cmp(t.origin) >= 0 {
				return steps, true
			}
			next, nextBits = t.bound, boundBits
		}
		if steps >= t.maxSteps {
			return steps, false
		}
		if x.Bit(0) == 0 {
			// Even: strip all trailing zero bits at once, unless that could
			// pass a verified value. In that case halve once at a time, to
			// stop at the first one reached. Never strip past the step limit.
			z := uint(min(uint64(x.TrailingZeroBits()), t.maxSteps-steps))
			// Comparing bit lengths settles most cases cheaply.
			bits := x.BitLen() - int(z)
			if bits < nextBits || (bits == nextBits && t.tmp.Rsh(x, z).Cmp(next) <= 0) {
				z = 1
			}
			x.Rsh(x, z)
			steps += uint64(z)
		} else {
			// Odd: x = 3x + 1, computed as (x << 1) + x + 1.
			t.tmp.Lsh(x, 1)
			x.Add(x, t.tmp)
			x.Add(x, t.one)
			steps++
		}
	}
}

func loadOrInit(path, start string, restart bool) (*State, error) {
	if !restart {
		data, err := os.ReadFile(path)
		if err == nil {
			var st State
			if err := json.Unmarshal(data, &st); err != nil {
				return nil, fmt.Errorf("state file %s is corrupt: %w", path, err)
			}
			if _, ok := new(big.Int).SetString(st.LastTested, 10); !ok {
				return nil, fmt.Errorf("state file %s has invalid last_tested %q", path, st.LastTested)
			}
			if _, ok := new(big.Int).SetString(st.Origin, 10); !ok {
				return nil, fmt.Errorf("state file %s has invalid origin %q", path, st.Origin)
			}
			if start != "" {
				fmt.Printf("Note: state file found, ignoring -start (use -restart to begin again).\n")
			}
			return &st, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}

	if start == "" {
		return nil, fmt.Errorf("no state file found at %s: use -start N to choose a starting number", path)
	}
	s, ok := new(big.Int).SetString(start, 10)
	if !ok || s.Sign() < 1 {
		return nil, fmt.Errorf("-start must be a positive integer, got %q", start)
	}
	return &State{
		Origin:     s.String(),
		LastTested: new(big.Int).Sub(s, big.NewInt(1)).String(),
	}, nil
}

// saveState writes atomically (temp file + rename) so a crash mid-write
// cannot corrupt the existing checkpoint.
func saveState(path string, st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".collatz-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
