package xcerb

import (
	"flag"
	"fmt"
	"os"
)

// rapidSeedEnv names the PRNG seed a run pins for pgregory.net/rapid; unset, each
// run draws a fresh sample. internal/chplan/rapid_seed_test.go says why the pin is
// per test binary and tests it.
const rapidSeedEnv = "CERBERUS_RAPID_SEED"

// init runs before flag.Parse, so an explicit `-rapid.seed` on the command line
// still wins: parsing assigns only the flags actually present in the arguments.
func init() {
	seed, ok := os.LookupEnv(rapidSeedEnv)
	if !ok || seed == "" {
		return
	}
	f := flag.Lookup("rapid.seed")
	if f == nil {
		// This binary does not link rapid under the tags it was built with.
		// The coverage lanes export the variable to every package in the
		// sweep, so that is the ordinary case, not an error.
		return
	}
	if err := f.Value.Set(seed); err != nil {
		fmt.Fprintf(os.Stderr, "%s=%q is not a seed rapid accepts: %v\n", rapidSeedEnv, seed, err)
		os.Exit(1)
	}
}
