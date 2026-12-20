package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/intercept"
)

func hasSignal(card *fingerprintCard, want string) bool {
	for _, s := range card.Signals {
		if s == want {
			return true
		}
	}
	return false
}

func hasPrior(card *fingerprintCard, id string) bool {
	for _, h := range card.Hypotheses {
		if h.ID == id {
			return true
		}
	}
	return false
}

// The measured failure this table exists for: neuron_shuffle had 926 distinct
// values covering 0..925 and the solver spent its whole budget enumerating
// structural permutations. That shape must select the seed-enumeration prior.
func TestFingerprintSmallPoolSelectsSeedPrior(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "shuffled.txt")
	var b strings.Builder
	for round := 0; round < 20; round++ {
		for i := 0; i < 926; i++ {
			fmt.Fprintf(&b, "%d ", (i*37+round*11)%926)
		}
		b.WriteByte('\n')
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	card, err := buildFingerprintCard([]string{p}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !hasSignal(card, sigNumbersSmall) || !hasSignal(card, sigNumbersRange) {
		t.Fatalf("signals missing small_pool/contiguous: %v", card.Signals)
	}
	if len(card.Hypotheses) == 0 || card.Hypotheses[0].ID != "small_pool_permutation" {
		t.Fatalf("top prior = %+v, want small_pool_permutation", card.Hypotheses)
	}
	if !strings.Contains(card.Hypotheses[0].Probe, "种子") {
		t.Errorf("probe should name seed enumeration: %q", card.Hypotheses[0].Probe)
	}
}

func TestFingerprintDateLikeSelectsDatePrior(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(p, []byte("seed=20261101\nbackup=20261102\nfallback=20261031\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	card, err := buildFingerprintCard([]string{p}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !hasSignal(card, sigDateLike) {
		t.Fatalf("date_like signal missing: %v", card.Signals)
	}
	if !hasPrior(card, "date_seed") {
		t.Fatalf("date_seed prior missing: %+v", card.Hypotheses)
	}
}

func TestFingerprintPcapSelectsLayersPrior(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cap.bin")
	data := append([]byte{0xd4, 0xc3, 0xb2, 0xa1}, make([]byte, 512)...)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	card, err := buildFingerprintCard([]string{p}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !hasSignal(card, sigPcap) {
		t.Fatalf("pcap signal missing: %v (magic=%q)", card.Signals, card.Files[0].Magic)
	}
	if !hasPrior(card, "pcap_layers") {
		t.Fatalf("pcap prior missing: %+v", card.Hypotheses)
	}
}

func TestFingerprintPromptKeywordsSelectInteractivePrior(t *testing.T) {
	card, err := buildFingerprintCard(nil, "题目给了 nc 1.2.3.4 31337，连接后多轮交互，每轮服务端会校验上一步")
	if err != nil {
		t.Fatal(err)
	}
	if !hasSignal(card, sigInteractive) {
		t.Fatalf("interactive signal missing: %v", card.Signals)
	}
	if !hasPrior(card, "interactive_service") {
		t.Fatalf("interactive prior missing: %+v", card.Hypotheses)
	}
	if len(card.Next) == 0 {
		t.Error("next_probes must not be empty")
	}
}

func TestFingerprintRejectsEmptyInput(t *testing.T) {
	in, _ := json.Marshal(map[string]any{})
	res, _ := tNewChallengeFingerprint().Call(context.Background(), in, nil)
	if !res.IsError {
		t.Fatalf("empty input must be rejected, got: %s", res.Flatten())
	}
}

func TestFingerprintPersistsCardAndIsRegistered(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(p, []byte("hello 1 2 3"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := intercept.WithReviewWorkingDirectory(context.Background(), dir)
	in, _ := json.Marshal(map[string]any{"paths": []string{p}, "prompt": "看这个文件"})
	res, _ := tNewChallengeFingerprint().Call(ctx, in, nil)
	if res.IsError {
		t.Fatalf("tool call failed: %s", res.Flatten())
	}
	if _, err := os.Stat(filepath.Join(dir, "fingerprint.json")); err != nil {
		t.Fatalf("fingerprint.json not written: %v", err)
	}

	// The tool must be reachable in the CTF roles AND eager: a decision-point tool
	// behind SearchExtraTools is the analyze_media failure mode again.
	found := false
	for _, tl := range CTFSessionTools("solver") {
		if tl.Name() == "challenge_fingerprint" {
			found = true
		}
	}
	if !found {
		t.Fatal("challenge_fingerprint missing from solver toolset")
	}
	if !eagerTools["challenge_fingerprint"] {
		t.Error("challenge_fingerprint must be eager")
	}
	if _, dropped := droppedForCTF["challenge_fingerprint"]; dropped {
		t.Error("challenge_fingerprint must never be dropped")
	}
}

func TestPriorIDsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range ctfPriors {
		if p.ID == "" || p.Hypothesis == "" || p.Probe == "" {
			t.Errorf("prior %q is missing id/hypothesis/probe", p.ID)
		}
		if seen[p.ID] {
			t.Errorf("duplicate prior id %q", p.ID)
		}
		seen[p.ID] = true
	}
}
