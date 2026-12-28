// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var when = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

func plan(id string) selfupdatewire.Plan {
	return selfupdatewire.Plan{UpdateID: id, CreatedAt: when, Snapshot: "preupdate-v0.5.0-20270102T100000Z.db"}
}

func result(id string, by selfupdatewire.Party) selfupdatewire.Result {
	return selfupdatewire.Result{UpdateID: id, By: by, Outcome: selfupdatewire.OutcomeFailed, StartedAt: when, FinishedAt: when}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func folderPath(dataDir string, names ...string) string {
	return filepath.Join(append([]string{dataDir, selfupdatewire.Dir}, names...)...)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	must(t, err)
	return info.Mode().Perm()
}

// read is one reader of the folder with the name of its file.
type read struct {
	name string
	read func(*exchange.Folder) (any, bool, error)
}

func reads() []read {
	return []read{
		{selfupdatewire.PlanFile, func(f *exchange.Folder) (any, bool, error) { return anyOf(f.ReadPlan()) }},
		{selfupdatewire.ClaimFile, func(f *exchange.Folder) (any, bool, error) { return anyOf(f.ReadClaim()) }},
		{selfupdatewire.JournalFile, func(f *exchange.Folder) (any, bool, error) { return anyOf(f.ReadJournal()) }},
		{selfupdatewire.ReadyFile, func(f *exchange.Folder) (any, bool, error) { return anyOf(f.ReadReady()) }},
		{selfupdatewire.ResultFile, func(f *exchange.Folder) (any, bool, error) { return anyOf(f.ReadResult()) }},
		{selfupdatewire.RolledBackFile, func(f *exchange.Folder) (any, bool, error) { return anyOf(f.ReadRolledBack()) }},
		{selfupdatewire.FailedLogFile, func(f *exchange.Folder) (any, bool, error) { return anyOf(f.ReadFailedLog()) }},
	}
}

func anyOf[T any](v T, present bool, err error) (any, bool, error) { return v, present, err }

// writeAll writes every file of the folder once.
func writeAll(t *testing.T, f *exchange.Folder) {
	t.Helper()
	must(t, f.WritePlan(plan("u1")))
	won, err := f.Claim(selfupdatewire.Claim{UpdateID: "u1", By: selfupdatewire.PartyHelper, At: when})
	must(t, err)
	if !won {
		t.Fatal("the first claim lost")
	}
	must(t, f.WriteJournal(selfupdatewire.Journal{UpdateID: "u1", Step: selfupdatewire.StepClaim}))
	must(t, f.WriteReady(selfupdatewire.Ready{UpdateID: "u1", Version: "v0.5.1", At: when}))
	won, err = f.WriteFirstResult(result("u1", selfupdatewire.PartyHelper))
	must(t, err)
	if !won {
		t.Fatal("the first result lost")
	}
	must(t, f.WriteRolledBack(selfupdatewire.RolledBack{UpdateID: "u1", Versions: []selfupdatewire.RolledBackVersion{{Version: "v0.5.1", At: when}}}))
	must(t, f.WriteFailedLog([]byte("boom\n")))
}

func TestFolderWritesWholeFiles(t *testing.T) {
	dir := t.TempDir()
	f := exchange.Open(dir)
	for _, r := range reads() {
		if _, present, err := r.read(f); present || err != nil {
			t.Fatalf("%s without a folder: present %v, err %v", r.name, present, err)
		}
	}
	must(t, f.Clear())
	if _, err := os.Stat(folderPath(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading and clearing must not make the folder: %v", err)
	}

	writeAll(t, f)
	if got := mode(t, folderPath(dir)); got != 0o700 {
		t.Errorf("folder mode %o, want 700", got)
	}
	want := []string{"claim.json", "failed.log", "journal.json", "plan.json", "ready.json", "result.json", "rolled-back.json"}
	if got := names(t, folderPath(dir)); !slices.Equal(got, want) {
		t.Fatalf("files %v, want %v (a temporary file must not stay)", got, want)
	}
	for _, name := range want {
		if got := mode(t, folderPath(dir, name)); got != 0o600 {
			t.Errorf("%s mode %o, want 600", name, got)
		}
	}

	got, present, err := f.ReadPlan()
	must(t, err)
	wantPlan := plan("u1")
	wantPlan.V = selfupdatewire.Version
	if !present || !reflect.DeepEqual(got, wantPlan) {
		t.Fatalf("plan read back: %v %+v, want %+v", present, got, wantPlan)
	}
	log, present, err := f.ReadFailedLog()
	must(t, err)
	if !present || string(log) != "boom\n" {
		t.Fatalf("log read back: %v %q", present, log)
	}

	// A second write replaces the file whole.
	must(t, f.WriteJournal(selfupdatewire.Journal{UpdateID: "u1", Step: selfupdatewire.StepStopped}))
	j, _, err := f.ReadJournal()
	must(t, err)
	if j.Step != selfupdatewire.StepStopped || j.V != 1 {
		t.Fatalf("journal %+v", j)
	}

	// A folder that someone opened wider is narrowed by the next write.
	must(t, os.Chmod(folderPath(dir), 0o755)) //nolint:gosec // the mode is what is under test
	must(t, f.WriteReady(selfupdatewire.Ready{UpdateID: "u1"}))
	if got := mode(t, folderPath(dir)); got != 0o700 {
		t.Errorf("folder mode %o after a write, want 700", got)
	}

	// Clear keeps the list of rolled back versions and the signatures, and nothing else.
	must(t, os.WriteFile(folderPath(dir, exchange.SignaturesFile), []byte("{}"), 0o600))
	must(t, os.WriteFile(folderPath(dir, ".plan.json-left"), []byte("{"), 0o600))
	must(t, f.Clear())
	if got, want := names(t, folderPath(dir)), []string{"rolled-back.json", "signatures.json"}; !slices.Equal(got, want) {
		t.Fatalf("after Clear: %v, want %v", got, want)
	}
}

func TestFolderRefusesWhatItCannotRead(t *testing.T) {
	huge := make([]byte, 1<<20+1)
	for i := range huge {
		huge[i] = ' '
	}
	copy(huge, `{"v":1}`)
	// elsewhere is a file outside the folder that would read well.
	elsewhere := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "elsewhere")
		must(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	for _, r := range reads() {
		cases := map[string]func(t *testing.T, path string){
			"too large":  func(t *testing.T, path string) { must(t, os.WriteFile(path, huge, 0o600)) },
			"not a file": func(t *testing.T, path string) { must(t, os.Mkdir(path, 0o700)) },
			"a link":     func(t *testing.T, path string) { must(t, os.Symlink(elsewhere(t, `{"v":1}`), path)) },
			"a pipe":     func(t *testing.T, path string) { must(t, syscall.Mkfifo(path, 0o600)) },
			// The claim and the first result may have two names, so a third is one too many for every file.
			"three names": func(t *testing.T, path string) {
				must(t, os.WriteFile(path, []byte(`{"v":1}`), 0o600))
				must(t, os.Link(path, path+".second"))
				must(t, os.Link(path, path+".third"))
			},
		}
		if r.name != selfupdatewire.ClaimFile && r.name != selfupdatewire.ResultFile {
			cases["another name too"] = func(t *testing.T, path string) { must(t, os.Link(elsewhere(t, `{"v":1}`), path)) }
		}
		if r.name != selfupdatewire.FailedLogFile {
			cases["another version"] = func(t *testing.T, path string) { must(t, os.WriteFile(path, []byte(`{"v":2}`), 0o600)) }
			cases["broken"] = func(t *testing.T, path string) { must(t, os.WriteFile(path, []byte(`{"v":1,`), 0o600)) }
			cases["empty"] = func(t *testing.T, path string) { must(t, os.WriteFile(path, nil, 0o600)) }
		}
		for what, arrange := range cases {
			t.Run(r.name+" "+what, func(t *testing.T) {
				dir := t.TempDir()
				must(t, os.Mkdir(folderPath(dir), 0o700))
				arrange(t, folderPath(dir, r.name))
				present, err := readWithout(t, r, dir)
				if err == nil || !present {
					t.Fatalf("present %v, err %v: what cannot be read is never absent", present, err)
				}
				if what == "another version" && !errors.Is(err, selfupdatewire.ErrVersion) {
					t.Errorf("err = %v, want ErrVersion", err)
				}
				if r.name == selfupdatewire.FailedLogFile && !errors.Is(err, exchange.ErrNotALog) && what != "too large" {
					t.Errorf("err = %v, want ErrNotALog", err)
				}
			})
		}
	}
}

// readWithout reads the file of r, and fails the test when the read does not come back, as the open of a pipe that
// waits for its writer does not.
func readWithout(t *testing.T, r read, dataDir string) (bool, error) {
	t.Helper()
	type answer struct {
		present bool
		err     error
	}
	done := make(chan answer, 1)
	go func() {
		_, present, err := r.read(exchange.Open(dataDir))
		done <- answer{present, err}
	}()
	a := testsupport.Await(t, "the read of "+r.name, done)
	return a.present, a.err
}

// The claim and the first result are made by linking a temporary file to their name, which is removed after. A crash in
// between leaves them with both names, and they are still the claim and the result.
func TestFolderReadsAFileLeftWithTwoNames(t *testing.T) {
	dir := t.TempDir()
	f := exchange.Open(dir)
	writeAll(t, f)
	for _, name := range []string{selfupdatewire.ClaimFile, selfupdatewire.ResultFile} {
		must(t, os.Link(folderPath(dir, name), folderPath(dir, "."+name+"-left")))
	}
	claim, there, err := f.ReadClaim()
	must(t, err)
	if !there || claim.UpdateID != "u1" || claim.By != selfupdatewire.PartyHelper {
		t.Errorf("the claim: %v %+v", there, claim)
	}
	res, there, err := f.ReadResult()
	must(t, err)
	if !there || res.UpdateID != "u1" {
		t.Errorf("the result: %v %+v", there, res)
	}
	// And the first of each still stands.
	if won, err := f.Claim(selfupdatewire.Claim{UpdateID: "u2", By: selfupdatewire.PartyServer}); err != nil || won {
		t.Errorf("a second claim: won %v, %v", won, err)
	}
	if won, err := f.WriteFirstResult(result("u2", selfupdatewire.PartyServer)); err != nil || won {
		t.Errorf("a second result: won %v, %v", won, err)
	}
}

// contend runs 32 callers of try at once and returns the numbers of those that won.
func contend(t *testing.T, try func(i int) (bool, error)) []int {
	t.Helper()
	const n = 32
	var (
		start = make(chan struct{})
		wg    sync.WaitGroup
		won   [n]bool
		errs  [n]error
	)
	for i := range n {
		wg.Go(func() {
			<-start
			won[i], errs[i] = try(i)
		})
	}
	close(start)
	wg.Wait()
	var winners []int
	for i := range n {
		must(t, errs[i])
		if won[i] {
			winners = append(winners, i)
		}
	}
	return winners
}

func TestClaimHasOneWinner(t *testing.T) {
	for range 10 {
		dir := t.TempDir()
		f := exchange.Open(dir)
		claim := func(i int) selfupdatewire.Claim {
			return selfupdatewire.Claim{V: 1, UpdateID: "u1", By: selfupdatewire.PartyHelper, At: when.Add(time.Duration(i) * time.Second)}
		}
		winners := contend(t, func(i int) (bool, error) { return exchange.Open(dir).Claim(claim(i)) })
		if len(winners) != 1 {
			t.Fatalf("winners %v, want one", winners)
		}
		got, present, err := f.ReadClaim()
		must(t, err)
		if !present || !reflect.DeepEqual(got, claim(winners[0])) {
			t.Fatalf("the others read %+v, want the claim of %d", got, winners[0])
		}
		if got := names(t, folderPath(dir)); !slices.Equal(got, []string{"claim.json"}) {
			t.Fatalf("files %v", got)
		}
		if got := mode(t, folderPath(dir, "claim.json")); got != 0o600 {
			t.Fatalf("mode %o", got)
		}
	}
}

func TestFirstResultWins(t *testing.T) {
	for range 10 {
		dir := t.TempDir()
		f := exchange.Open(dir)
		res := func(i int) selfupdatewire.Result {
			r := result("u1", selfupdatewire.PartyServer)
			r.V, r.FinishedAt = 1, when.Add(time.Duration(i)*time.Second)
			return r
		}
		winners := contend(t, func(i int) (bool, error) { return exchange.Open(dir).WriteFirstResult(res(i)) })
		if len(winners) != 1 {
			t.Fatalf("winners %v, want one", winners)
		}
		got, present, err := f.ReadResult()
		must(t, err)
		if !present || !reflect.DeepEqual(got, res(winners[0])) {
			t.Fatalf("result %+v, want that of %d", got, winners[0])
		}
		// WriteResult replaces the one that is there.
		second := res(winners[0])
		second.DeliveredAt = when.Add(time.Hour)
		must(t, f.WriteResult(second))
		got, _, err = f.ReadResult()
		must(t, err)
		if !reflect.DeepEqual(got, second) {
			t.Fatalf("result %+v, want %+v", got, second)
		}
		won, err := f.WriteFirstResult(res(99))
		must(t, err)
		if won {
			t.Fatal("a later first result won")
		}
	}
}

func TestEndedByOther(t *testing.T) {
	write := func(name, body string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) { must(t, os.WriteFile(folderPath(dir, name), []byte(body), 0o600)) }
	}
	claimBy := func(p selfupdatewire.Party) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			_, err := exchange.Open(dir).Claim(selfupdatewire.Claim{UpdateID: "u1", By: p, At: when})
			must(t, err)
		}
	}
	resultBy := func(p selfupdatewire.Party) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) { must(t, exchange.Open(dir).WriteResult(result("u1", p))) }
	}
	planOf := func(id string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) { must(t, exchange.Open(dir).WritePlan(plan(id))) }
	}
	for _, tc := range []struct {
		name  string
		files []func(t *testing.T, dir string)
		ended bool
		fails bool
	}{
		{"its plan and nothing else", []func(*testing.T, string){planOf("u1")}, false, false},
		{"its own claim", []func(*testing.T, string){planOf("u1"), claimBy(selfupdatewire.PartyHelper)}, false, false},
		{"its own result", []func(*testing.T, string){planOf("u1"), claimBy(selfupdatewire.PartyHelper), resultBy(selfupdatewire.PartyHelper)}, false, false},
		{"a result by the server", []func(*testing.T, string){planOf("u1"), claimBy(selfupdatewire.PartyHelper), resultBy(selfupdatewire.PartyServer)}, true, false},
		{"a claim by the server", []func(*testing.T, string){planOf("u1"), claimBy(selfupdatewire.PartyServer)}, true, false},
		{"a plan of another update", []func(*testing.T, string){planOf("u2"), claimBy(selfupdatewire.PartyHelper)}, true, false},
		{"no plan", []func(*testing.T, string){claimBy(selfupdatewire.PartyHelper)}, true, false},
		{"an empty folder", nil, true, false},
		{"a result that cannot be read", []func(*testing.T, string){planOf("u1"), write("result.json", "{")}, false, true},
		{"a claim that cannot be read", []func(*testing.T, string){planOf("u1"), write("claim.json", `{"v":2}`)}, false, true},
		{"a plan that cannot be read", []func(*testing.T, string){write("plan.json", "")}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			must(t, os.Mkdir(folderPath(dir), 0o700))
			for _, f := range tc.files {
				f(t, dir)
			}
			ended, err := exchange.Open(dir).EndedByOther("u1")
			if (err != nil) != tc.fails {
				t.Fatalf("err = %v, want an error: %v", err, tc.fails)
			}
			if err == nil && ended != tc.ended {
				t.Fatalf("ended = %v, want %v", ended, tc.ended)
			}
		})
	}
}

func TestUnfinished(t *testing.T) {
	unfinished := func(t *testing.T, dir string, want, fails bool) {
		t.Helper()
		got, err := exchange.Unfinished(dir)
		if got != want || (err != nil) != fails {
			t.Fatalf("Unfinished = %v, %v; want %v, error %v", got, err, want, fails)
		}
	}
	dir := t.TempDir()
	f := exchange.Open(dir)
	unfinished(t, dir, false, false)
	must(t, f.WritePlan(plan("u1")))
	unfinished(t, dir, true, false)
	_, err := f.Claim(selfupdatewire.Claim{UpdateID: "u1", By: selfupdatewire.PartyHelper, At: when})
	must(t, err)
	unfinished(t, dir, true, false)
	must(t, f.WriteResult(result("u0", selfupdatewire.PartyHelper)))
	unfinished(t, dir, true, false) // a result of another update is not this plan's
	must(t, f.WriteResult(result("u1", selfupdatewire.PartyHelper)))
	unfinished(t, dir, false, false)

	// What cannot be read counts as unfinished.
	must(t, os.WriteFile(folderPath(dir, "result.json"), []byte("{"), 0o600))
	unfinished(t, dir, true, true)
	must(t, os.Remove(folderPath(dir, "result.json")))
	must(t, os.WriteFile(folderPath(dir, "plan.json"), []byte(`{"v":2}`), 0o600))
	unfinished(t, dir, true, true)
}

// A file that cannot be read is put aside under another name, where it can still be looked at.
func TestSetAside(t *testing.T) {
	dir := t.TempDir()
	f := exchange.Open(dir)
	// Nothing to put aside, and no folder.
	must(t, f.SetAside(selfupdatewire.PlanFile))

	must(t, f.WritePlan(plan("a")))
	for _, half := range []string{"{", "["} { // the second one takes the first one's place
		must(t, os.WriteFile(folderPath(dir, selfupdatewire.PlanFile), []byte(half), 0o600))
		must(t, f.SetAside(selfupdatewire.PlanFile))
		if _, there, err := f.ReadPlan(); there || err != nil {
			t.Fatalf("the plan is still there: %v %v", there, err)
		}
		kept, err := os.ReadFile(folderPath(dir, selfupdatewire.PlanFile+".unreadable"))
		must(t, err)
		if string(kept) != half {
			t.Errorf("kept %q, want %q", kept, half)
		}
	}
	must(t, f.SetAside(selfupdatewire.PlanFile))
	must(t, f.Clear())
	if got := names(t, folderPath(dir)); len(got) != 0 {
		t.Errorf("after Clear the folder holds %q", got)
	}
}

// The names that are frozen are the ones this program uses for its lock, its database and its snapshots (D-66).
func TestFrozenNamesAreThisProgramsOwn(t *testing.T) {
	if datadir.LockFile != selfupdatewire.LockFile {
		t.Errorf("the lock file is %q, frozen as %q", datadir.LockFile, selfupdatewire.LockFile)
	}
	if store.DatabaseFile != selfupdatewire.DatabaseFile {
		t.Errorf("the database is %q, frozen as %q", store.DatabaseFile, selfupdatewire.DatabaseFile)
	}
	if got, want := (backup.Marker{Snapshot: "x.db"}).SnapshotPath("/d"), filepath.Join("/d", selfupdatewire.BackupsDir, "x.db"); got != want {
		t.Errorf("a snapshot is at %q, frozen as %q", got, want)
	}
}
