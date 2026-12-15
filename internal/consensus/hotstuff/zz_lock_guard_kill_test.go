// Review harness for fix/lowered-lock-restart-guard (c4d8837), not part of
// the branch: four members, each with its own on-disk MDBX store (and, in
// the "separate" variant, its own vote store), run real proposals, Round-1
// votes, PrepareQCs, CommitVotes and Decides through Service as the vote
// journal. A child process runs the cluster and dies by SIGKILL (from the
// parent at a random moment, or from itself right before or right after a
// chosen CommitVote journal write, or right after a periodic snapshot).
// The next child restarts every member from its store through openVoteStore
// and recoverState with the guard ON and exits 3 if any member is refused.
// Between children the parent reads every record and checks lock >= commit
// vote (and the same hash at an equal view).
//
//	N42_KG_RUN=1 go test -tags nosqlite,noboltdb -run '^TestKGKill' -v ./internal/consensus/hotstuff/
package hotstuff

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

type kgNode struct {
	idx       int
	db        kv.RwDB
	s         *Service
	e         *ConsensusEngine
	out       chan EngineOutput
	withheld  []kgImport // p1: durable notices not delivered yet
	floorUsed string
}

type kgImport struct{ hash, parent types.Hash }

type kgNet struct {
	t        *testing.T
	setup    *testSetup
	mode     string // "native" | "p1"
	separate bool
	rng      *rand.Rand
	nodes    []*kgNode
	salt     uint32
	dropP    float64
	lateP    float64

	parents   map[types.Hash]kgImport // block -> (view in hash, parent)
	pfile     *os.File
	killAt    int    // commit-vote journal write number to die at (0: never)
	killWhere string // "before" | "after" | "snap"
	cvWrites  int
	snaps     int
	commits   int
	timeouts  int
}

type kgJournal struct {
	net    *kgNet
	s      *Service
	lastCV ViewNumber
}

func kgDie() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	time.Sleep(time.Hour)
}

func (j *kgJournal) JournalVote(st *ConsensusState) error {
	n := j.net
	isCV := st.LastCommitVotedView > j.lastCV
	if isCV {
		n.cvWrites++
		if n.killWhere == "before" && n.killAt == n.cvWrites {
			kgDie()
		}
	}
	err := j.s.JournalVote(st)
	if isCV && err == nil {
		j.lastCV = st.LastCommitVotedView
		if n.killWhere == "after" && n.killAt == n.cvWrites {
			kgDie()
		}
	}
	return err
}

func kgOpen(path string) (kv.RwDB, error) {
	return mdbx.NewMDBX(log.New()).Path(path).MapSize(256 * datasize.MB).GrowthStep(4 * datasize.MB).
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return kv.TableCfg{modules.HotStuffState: kv.TableCfgItem{}} }).
		Open(context.Background())
}

// start builds node i over its store exactly as Service.Start does (open
// the vote store, recover, seed, install the journal). The guard is on.
func (n *kgNet) start(root string, i int, first bool) error {
	node := n.nodes[i]
	out := make(chan EngineOutput, 1<<16)
	var e *ConsensusEngine
	if n.mode == "p1" {
		e = NewConsensusEngine(ValidatorIndex(i), n.setup.keys[i], n.setup.vs, 1000, 10000, out)
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(n.setup.vs)
	} else {
		em := NewEpochManagerWithLength(n.setup.vs, 10)
		e = NewConsensusEngineWithEpochManager(ValidatorIndex(i), n.setup.keys[i], em, 1000, 10000, out)
	}
	e.SetSelfAddress(n.setup.validators[i].Address)
	s := NewService(&HotStuff{engine: e}, nil, node.db, "test", "test")
	if n.separate {
		if err := s.ConfigureVoteStore(filepath.Join(root, fmt.Sprintf("n%d", i), "votes"), types.Hash{42}, true); err != nil {
			return err
		}
	}
	// Production: a genesis start passes --consensus.vote-floor 0. On a
	// restart the script may pass a floor again or not; both are tried.
	node.floorUsed = "none"
	if first || n.rng.Intn(2) == 0 {
		if err := s.SetOperatorVoteFloor(0); err != nil {
			return err
		}
		node.floorUsed = "0"
	}
	if err := s.openVoteStore(); err != nil {
		return fmt.Errorf("openVoteStore: %w", err)
	}
	if err := s.recoverState(); err != nil {
		return fmt.Errorf("recoverState: %w", err)
	}
	if err := s.seedVoteStore(); err != nil {
		return fmt.Errorf("seedVoteStore: %w", err)
	}
	e.SetVoteJournal(&kgJournal{net: n, s: s, lastCV: e.SnapshotState().LastCommitVotedView})
	node.s, node.e, node.out = s, e, out
	return nil
}

func (n *kgNet) deliver(j int, msg ConsensusMsg) {
	err := n.nodes[j].e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
	if os.Getenv("N42_KG_DEBUG") != "" {
		v, _ := rsMsgViewKG(&msg)
		fmt.Printf("DLV to n%d type=%v view=%d err=%v\n", j, msg.Type, v, err)
	}
}

func rsMsgViewKG(msg *ConsensusMsg) (ViewNumber, bool) {
	switch p := msg.Payload.(type) {
	case *Proposal:
		return p.View, true
	case *PrepareQCMsg:
		return p.View, true
	case *Decide:
		return p.View, true
	case *TimeoutMessage:
		return p.View, true
	case *Vote:
		return p.View, true
	case *CommitVote:
		return p.View, true
	}
	return 0, false
}

func (n *kgNet) route(i int, o EngineOutput) {
	node := n.nodes[i]
	switch o.Type {
	case OutputBroadcast:
		for j := range n.nodes {
			if j != i && n.rng.Float64() >= n.dropP {
				n.deliver(j, *o.Message)
			}
		}
	case OutputSendToValidator:
		j := int(o.Target)
		if j < len(n.nodes) && (j == i || n.rng.Float64() >= n.dropP) {
			n.deliver(j, *o.Message)
		}
	case OutputBlockCommitted:
		n.commits++
		node.s.handleOutput(o, time.Now())
	case OutputViewChanged, OutputEpochTransition, OutputEpochStaged:
		node.s.handleOutput(o, time.Now())
	}
}

func (n *kgNet) pump() {
	for progress := true; progress; {
		progress = false
		for i, node := range n.nodes {
			for _, o := range drainOutputs(node.out) {
				progress = true
				n.route(i, o)
			}
		}
	}
}

func (n *kgNet) hash(v ViewNumber) types.Hash {
	var h types.Hash
	binary.BigEndian.PutUint64(h[0:8], uint64(v))
	binary.BigEndian.PutUint32(h[8:12], n.salt)
	h[31] = 0x6B
	return h
}

func (n *kgNet) leader(v ViewNumber) int { return int(n.nodes[0].e.LeaderForView(v, n.setup.vs)) }

func (n *kgNet) round(v ViewNumber) {
	h := n.hash(v)
	L := n.leader(v)
	// A leader that already proposed in v before a crash re-proposes the
	// same block (what the seal reservation and AM38 item 9 make it do).
	if voted, ok := n.nodes[L].e.roundState.VotedHashInView(v); ok {
		h = voted
	} else if r := n.nodes[L].e.sealReservedView; r == v {
		h = n.nodes[L].e.sealReservedHash
	}
	parent := n.nodes[L].e.LockedQC().BlockHash
	if n.mode == "p1" {
		parent = p1OwnParent(n.nodes[L].e)
	}
	if b, ok := n.parents[h]; ok {
		parent = b.parent
	} else {
		n.parents[h] = kgImport{h, parent}
		fmt.Fprintf(n.pfile, "%x %x %d\n", h[:], parent[:], v)
		_ = n.pfile.Sync()
	}
	for i, node := range n.nodes {
		e := node.e
		if n.mode != "p1" {
			_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent})
			continue
		}
		if i == L {
			e.noteProfile1Header(h, v, parent)
		} else {
			e.noteProfile1HeaderView(h, v)
		}
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockHeaderKnown, Hash: h, ParentHash: parent})
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: h, ParentHash: parent})
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent, PrePersist: true, Executed: true})
		if n.rng.Float64() < n.lateP {
			node.withheld = append(node.withheld, kgImport{h, parent})
		} else {
			_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent})
		}
	}
	le := n.nodes[L].e
	if os.Getenv("N42_KG_DEBUG") != "" {
		le.mu.Lock()
		r1 := le.productionRefusedBlockLocked(v, h)
		r2 := le.restoreProductionRefusedLocked()
		ph := le.roundState.Phase()
		le.mu.Unlock()
		fmt.Printf("DBG v=%d L=%d refused=%q restore=%q phase=%v lock=%d\n", v, L, r1, r2, ph, le.LockedQC().View)
	}
	_ = le.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h})
	n.pump()
	if os.Getenv("N42_KG_DEBUG") != "" {
		for _, node := range n.nodes {
			vv, vh, cv, _ := node.e.roundState.VoteCommitments()
			fl, fp := node.e.VoteFloor()
			fmt.Printf("DBG   n%d view=%d lock=%d voted=%d/%x cv=%d floor=%d pend=%v\n", node.idx, node.e.CurrentView(), node.e.LockedQC().View, vv, vh[:2], cv, fl, fp)
		}
	}
}

func (n *kgNet) timeoutRound() {
	n.timeouts++
	for _, node := range n.nodes {
		_ = timeoutNow(node.e)
	}
	n.pump()
}

func (n *kgNet) maybeChores() {
	for _, node := range n.nodes {
		if len(node.withheld) > 0 && n.rng.Float64() < 0.5 {
			for _, w := range node.withheld {
				_ = node.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: w.hash, ParentHash: w.parent})
			}
			node.withheld = nil
		}
		if n.rng.Float64() < 0.3 {
			node.s.persistState() // the periodic snapshot
			n.snaps++
			if n.killWhere == "snap" && n.killAt == n.snaps {
				kgDie()
			}
		}
	}
	n.pump()
}

func kgEnvInt(name string) int {
	v, _ := strconv.Atoi(os.Getenv(name))
	return v
}

// TestKGHelper is the child process.
func TestKGHelper(t *testing.T) {
	root := os.Getenv("N42_KG_ROOT")
	if root == "" {
		t.Skip("subprocess helper")
	}
	run := kgEnvInt("N42_KG_RUNIDX")
	n := &kgNet{
		t: t, setup: deterministicVoteSetup(t), mode: os.Getenv("N42_KG_MODE"), separate: os.Getenv("N42_KG_SEP") == "1",
		rng: rand.New(rand.NewSource(int64(kgEnvInt("N42_KG_SEED")))), salt: uint32(run),
		dropP: 0.05, lateP: 0.3, killAt: kgEnvInt("N42_KG_KILLAT"), killWhere: os.Getenv("N42_KG_WHERE"),
	}
	n.parents = map[types.Hash]kgImport{}
	if raw, err := os.ReadFile(filepath.Join(root, "parents.txt")); err == nil {
		for _, l := range strings.Split(string(raw), "\n") {
			var hb, pb []byte
			var v uint64
			if _, err := fmt.Sscanf(l, "%x %x %d", &hb, &pb, &v); err == nil && len(hb) == 32 && len(pb) == 32 {
				n.parents[types.BytesToHash(hb)] = kgImport{types.BytesToHash(hb), types.BytesToHash(pb)}
			}
		}
	}
	pf, err := os.OpenFile(filepath.Join(root, "parents.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	n.pfile = pf
	for i := 0; i < 4; i++ {
		db, err := kgOpen(filepath.Join(root, fmt.Sprintf("n%d", i), "main"))
		if err != nil {
			t.Fatal(err)
		}
		n.nodes = append(n.nodes, &kgNode{idx: i, db: db})
	}
	for i := 0; i < 4; i++ {
		if err := n.start(root, i, run == 0); err != nil {
			msg := fmt.Sprintf("run %d node %d floor=%s: %v", run, i, n.nodes[i].floorUsed, err)
			_ = os.WriteFile(filepath.Join(root, "refused.txt"), []byte(msg), 0o644)
			fmt.Println("KG-REFUSED", msg)
			os.Exit(3)
		}
	}
	// What recoverState's appliedOnRecovery does with a chain: the committed
	// block and the lock's block are applied here, so they count as imported.
	for _, node := range n.nodes {
		st := node.e.SnapshotState()
		for _, qc := range []QuorumCertificate{st.LastCommittedQC, node.e.LockedQC()} {
			if b, ok := n.parents[qc.BlockHash]; ok {
				node.e.MarkImportedOnRecovery(qc.BlockHash, b.parent)
				if n.mode == "p1" {
					node.e.noteProfile1Header(qc.BlockHash, qc.View, b.parent)
				}
			}
		}
	}
	if os.Getenv("N42_KG_STATE") != "" {
		for _, node := range n.nodes {
			vv, _, cv, _ := node.e.roundState.VoteCommitments()
			tcv := ViewNumber(0)
			if tc := node.e.roundState.HighestTC(); tc != nil {
				tcv = tc.View
			}
			st := node.e.SnapshotState()
			etc := ViewNumber(0)
			if st.EntryTC != nil {
				etc = st.EntryTC.View
			}
			fmt.Printf("START n%d view=%d lock=%d committed=%d voted=%d cv=%d timeout=%d highTC=%d entryTC=%d\n", node.idx, node.e.CurrentView(),
				node.e.LockedQC().View, st.LastCommittedQC.View, vv, cv, node.e.roundState.HighestTimeoutView(), tcv, etc)
		}
	}
	startView := ViewNumber(0)
	for _, node := range n.nodes {
		startView = max(startView, node.e.CurrentView())
	}
	steps := kgEnvInt("N42_KG_STEPS")
	for step := 0; step < steps; step++ {
		v := ViewNumber(0)
		for _, node := range n.nodes {
			v = max(v, node.e.CurrentView())
		}
		L := n.leader(v)
		if n.nodes[L].e.CurrentView() == v && n.nodes[L].e.roundState.Phase() == PhaseWaitingForProposal && n.rng.Float64() > 0.1 {
			n.round(v)
		} else {
			n.timeoutRound()
		}
		n.maybeChores()
	}
	if os.Getenv("N42_KG_STATE") != "" {
		for _, node := range n.nodes {
			vv, _, cv, _ := node.e.roundState.VoteCommitments()
			fmt.Printf("STATE n%d view=%d phase=%v lock=%d committed=%d voted=%d cv=%d timeout=%d\n", node.idx, node.e.CurrentView(),
				node.e.roundState.Phase(), node.e.LockedQC().View, node.e.SnapshotState().LastCommittedQC.View, vv, cv, node.e.roundState.HighestTimeoutView())
		}
	}
	endView := ViewNumber(0)
	for _, node := range n.nodes {
		endView = max(endView, node.e.CurrentView())
	}
	fmt.Printf("KG-DONE run=%d views %d->%d commits=%d cvwrites=%d timeouts=%d\n", run, startView, endView, n.commits, n.cvWrites, n.timeouts)
	os.Exit(0)
}

type kgStats struct {
	runs, signalKills, selfKills, finished, refused int
	records, cvRecords, eqView                     int
	maxView                                        ViewNumber
}

// kgCheckRecords reads every member's record(s) and checks the invariant the
// guard enforces.
func kgCheckRecords(t *testing.T, root string, separate bool, st *kgStats) {
	t.Helper()
	paths := []string{"main"}
	if separate {
		paths = append(paths, "votes")
	}
	for i := 0; i < 4; i++ {
		for _, p := range paths {
			dir := filepath.Join(root, fmt.Sprintf("n%d", i), p)
			if _, err := os.Stat(dir); err != nil {
				continue
			}
			db, err := kgOpen(dir)
			if err != nil {
				t.Fatalf("open %s: %v", dir, err)
			}
			var rec *ConsensusState
			err = db.View(context.Background(), func(tx kv.Tx) error {
				var e error
				rec, e = LoadConsensusState(tx)
				return e
			})
			db.Close()
			if err != nil {
				t.Fatalf("load %s: %v", dir, err)
			}
			if rec == nil {
				continue
			}
			st.records++
			st.maxView = max(st.maxView, rec.View)
			if rec.LastCommitVotedView > 0 {
				st.cvRecords++
			}
			if rec.LastCommitVotedView == rec.LockedQC.View && rec.LastCommitVotedView > 0 {
				st.eqView++
			}
			if err := checkRestoredLockCoversCommitVote(rec); err != nil {
				t.Errorf("record %s violates the guard: %v (lock %d %x, cv %d %x)", dir, err,
					rec.LockedQC.View, rec.LockedQC.BlockHash[:4], rec.LastCommitVotedView, rec.LastCommitVotedHash[:4])
			}
		}
	}
}

func kgKill(t *testing.T, mode string, separate bool) {
	if os.Getenv("N42_KG_RUN") == "" {
		t.Skip("set N42_KG_RUN=1 (long, spawns processes)")
	}
	runs := 40
	if v := kgEnvInt("N42_KG_RUNS"); v > 0 {
		runs = v
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	st := &kgStats{}
	sep := "0"
	if separate {
		sep = "1"
	}
	for run := 0; run < runs; run++ {
		where, killAt := "", 0
		switch r := rng.Intn(4); r {
		case 0:
			where = "" // the parent kills at a random moment
		case 1:
			where, killAt = "before", 1+rng.Intn(800)
		case 2:
			where, killAt = "after", 1+rng.Intn(800)
		case 3:
			where, killAt = "snap", 1+rng.Intn(400)
		}
		cmd := exec.Command(binary, "-test.run=^TestKGHelper$", "-test.count=1")
		cmd.Env = append(os.Environ(),
			"N42_KG_ROOT="+root, "N42_KG_MODE="+mode, "N42_KG_SEP="+sep,
			"N42_KG_RUNIDX="+strconv.Itoa(run), "N42_KG_SEED="+strconv.FormatInt(rng.Int63(), 10),
			"N42_KG_KILLAT="+strconv.Itoa(killAt), "N42_KG_WHERE="+where, "N42_KG_STEPS=400")
		var outBuf strings.Builder
		cmd.Stdout, cmd.Stderr = &outBuf, &outBuf
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		var werr error
		if where == "" {
			select {
			case werr = <-done:
			case <-time.After(time.Duration(50+rng.Intn(8000)) * time.Millisecond):
				_ = cmd.Process.Signal(syscall.SIGKILL)
				werr = <-done
			}
		} else {
			werr = <-done
		}
		st.runs++
		ws := cmd.ProcessState.Sys().(syscall.WaitStatus)
		switch {
		case ws.Signaled() && where == "":
			st.signalKills++
		case ws.Signaled():
			st.selfKills++
		case ws.ExitStatus() == 3:
			st.refused++
			t.Errorf("run %d (%s %d): restart REFUSED: %s", run, where, killAt, kgLine(outBuf.String(), "KG-REFUSED"))
		case werr == nil:
			st.finished++
		default:
			t.Fatalf("run %d: child failed: %v\n%s", run, werr, outBuf.String())
		}
		if l := kgLine(outBuf.String(), "KG-DONE"); l != "" {
			t.Logf("run %d %-6s: %s", run, where, l)
		} else {
			t.Logf("run %d %-6s %d: killed (%v)", run, where, killAt, ws.Signal())
		}
		kgCheckRecords(t, root, separate, st)
		if st.refused > 0 {
			break
		}
	}
	// One last start of every member, guard on.
	t.Logf("%s separate=%v: runs=%d parent-SIGKILL=%d self-SIGKILL=%d finished=%d refused=%d; records checked=%d (with a commit vote %d, lock at the commit-vote view %d), highest persisted view %d",
		mode, separate, st.runs, st.signalKills, st.selfKills, st.finished, st.refused, st.records, st.cvRecords, st.eqView, st.maxView)
}

func kgLine(s, prefix string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func TestKGKillNativeMain(t *testing.T)     { kgKill(t, "native", false) }
func TestKGKillNativeSeparate(t *testing.T) { kgKill(t, "native", true) }
func TestKGKillP1Main(t *testing.T)         { kgKill(t, "p1", false) }
func TestKGKillP1Separate(t *testing.T)     { kgKill(t, "p1", true) }
