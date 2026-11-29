package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// TestService_CertifiedHeaderCommit accepts only a header CommitQC that
// verifies in the commit domain, and never touches the producer.
func TestService_CertifiedHeaderCommit(t *testing.T) {
	s, setup, producer, _ := hsTNewNotifyService(t)
	target := types.Hash{0x42}
	const view ViewNumber = 3

	build := func(msg []byte, signers int) []byte {
		t.Helper()
		vc := NewVoteCollector(view, target, setup.vs.Len())
		for i := 0; i < signers; i++ {
			if err := vc.AddVote(ValidatorIndex(i), setup.keys[i].Sign(msg)); err != nil {
				t.Fatal(err)
			}
		}
		qc, err := vc.BuildQCWithMessage(setup.vs, msg)
		if err != nil {
			t.Fatal(err)
		}
		extra, err := buildHeaderExtra(view, qc)
		if err != nil {
			t.Fatal(err)
		}
		return extra
	}

	if _, ok := s.CertifiedHeaderCommit(nil); ok {
		t.Fatal("empty extra certified")
	}
	if _, ok := s.CertifiedHeaderCommit([]byte{1, 2, 3}); ok {
		t.Fatal("undecodable extra certified")
	}
	got, ok := s.CertifiedHeaderCommit(build(CommitSigningMessage(view, target), 3))
	if !ok || got != target {
		t.Fatalf("commit QC: got %s ok=%v, want %s", got, ok, target)
	}
	// A prepare-domain QC for the same block is not a commit proof.
	if _, ok := s.CertifiedHeaderCommit(build(SigningMessage(view, target), 3)); ok {
		t.Fatal("prepare-domain QC certified as a commit")
	}
	if len(producer.committed) != 0 {
		t.Fatalf("certifier committed %v", producer.committed)
	}
}
