package spec

import (
	"testing"

	"golang.org/x/tools/txtar"
)

// TestLoadParityExemptRequiresAnIssueForAnOpenDefect pins the citation an
// open-defect exemption must carry, and that no other reason needs one.
func TestLoadParityExemptRequiresAnIssueForAnOpenDefect(t *testing.T) {
	t.Parallel()
	load := func(reason, detail string) error {
		c := &Case{Name: "synthetic", archive: txtar.Parse([]byte(
			"-- " + SectionParityExempt + " --\nreason: " + reason + "\ndetail: " + detail + "\n",
		))}
		_, _, err := LoadParityExempt(c)
		return err
	}
	if err := load(ReasonOpenDefect, "the stage runs in Go after the rows return"); err == nil {
		t.Fatal("an open-defect exemption citing no issue was accepted")
	}
	if err := load(ReasonOpenDefect, "the stage runs in Go after the rows return; #4943"); err != nil {
		t.Fatalf("an open-defect exemption citing #4943 was rejected: %v", err)
	}
	if err := load(ReasonVacuousEmptyInput, "the seed lands no rows"); err != nil {
		t.Fatalf("a structural reason was required to cite an issue: %v", err)
	}
}
