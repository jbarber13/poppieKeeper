// keeper-state is the human lever for the v2 keeper's holds: operator
// holds on names (set when an asset is paused on the oracle, D21), Reality
// control trips (beacon upgrade, registry replaced) and delisted holds.
// Each clears only after review, so a keeper run never resumes a name on
// its own.
//
// Usage (state file from POPPIE_STATE_PATH, or POPPIE_HALT_DIR plus
// POPPIE_CHAIN as the keeper uses; loads .env like the local binaries):
//
//	keeper-state show                      holds, trips and delisted names
//	keeper-state hold <symbol> <reason>    hold a name by hand
//	keeper-state clear-hold <symbol>       release a name's hold
//	keeper-state clear-trip <index|all>    clear Reality control trips
//	keeper-state clear-delisted <token>    release a delisted/relisted token
//
// Run it between keeper runs: the file backend has no locking. A production
// store needs conditional writes (docs/production/Keeper.md).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/pkg/app"
	"github.com/oku-trade/poppie/pkg/issuers/reality"
	"github.com/oku-trade/poppie/pkg/keeperstate"
)

func main() {
	app.LoadDotEnv()
	if len(os.Args) < 2 {
		usage()
	}
	f := keeperstate.File{Path: statePath()}
	st, err := f.Load()
	fatal(err)
	var book reality.Book
	fatal(st.Issuer(reality.Name, &book))

	switch os.Args[1] {
	case "show":
		out := map[string]any{"state": f.Path, "updated_at": st.UpdatedAt}
		holds := map[string]*keeperstate.Hold{}
		for sym, n := range st.Names {
			if n.Hold != nil {
				holds[sym] = n.Hold
			}
		}
		out["holds"], out["reality_trips"], out["reality_delisted"] = holds, book.Trips, book.Delisted
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		if len(holds)+len(book.Trips)+len(book.Delisted) > 0 {
			os.Exit(3) // scriptable: non-zero while anything is held
		}
		return
	case "hold":
		need(4)
		st.Get(os.Args[2]).Hold = &keeperstate.Hold{Code: "manual", Reason: os.Args[3], Since: time.Now().UTC()}
	case "clear-hold":
		need(3)
		n, ok := st.Names[os.Args[2]]
		if !ok || n.Hold == nil {
			fatal(fmt.Errorf("%s has no hold", os.Args[2]))
		}
		// Released, not deleted: the asset may still be paused on the
		// oracle until the keeper's next push; the keeper drops the hold
		// once it sees the asset unpaused.
		n.Hold.Released = true
	case "clear-trip":
		need(3)
		if os.Args[2] == "all" {
			book.Trips = nil
		} else {
			i, err := strconv.Atoi(os.Args[2])
			if err != nil || i < 0 || i >= len(book.Trips) {
				fatal(fmt.Errorf("trip index %q out of range (%d trips)", os.Args[2], len(book.Trips)))
			}
			book.Trips = append(book.Trips[:i], book.Trips[i+1:]...)
		}
		fatal(st.SetIssuer(reality.Name, &book))
	case "clear-delisted":
		need(3)
		t := common.HexToAddress(os.Args[2])
		if _, ok := book.Delisted[t]; !ok {
			fatal(fmt.Errorf("%s is not held as delisted", t.Hex()))
		}
		delete(book.Delisted, t)
		fatal(st.SetIssuer(reality.Name, &book))
	default:
		usage()
	}
	fatal(f.Save(st))
	fmt.Println("saved", f.Path, "- takes effect on the next keeper run")
}

func statePath() string {
	if p := os.Getenv("POPPIE_STATE_PATH"); p != "" {
		return p
	}
	dir, chain := os.Getenv("POPPIE_HALT_DIR"), os.Getenv("POPPIE_CHAIN")
	if dir == "" || chain == "" {
		fatal(fmt.Errorf("set POPPIE_STATE_PATH, or POPPIE_HALT_DIR and POPPIE_CHAIN"))
	}
	return filepath.Join(dir, "state-"+chain+".json")
}

func need(n int) {
	if len(os.Args) < n {
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: keeper-state show | hold <symbol> <reason> | clear-hold <symbol> | clear-trip <index|all> | clear-delisted <token>")
	os.Exit(2)
}

func fatal(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
