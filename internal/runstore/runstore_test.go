package runstore

import "testing"

func TestStepSnapshots(t *testing.T) {
	r, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.WriteMeta(Meta{ID: r.ID, InitialSnapshot: "S0", FinalSnapshot: "SF"}); err != nil {
		t.Fatal(err)
	}
	for i, snap := range []string{"B1", "B2", "B3"} {
		r.AppendEvent(Event{Seq: i + 1, Step: i + 1, Lane: 0, SnapshotBefore: snap})
	}
	r.AppendEvent(Event{Seq: 4, Step: 1, Lane: 1, SnapshotBefore: "LANE1"}) // other lanes must not interfere

	cases := []struct {
		step          int
		before, after string
	}{
		{0, "S0", "B1"},
		{1, "B1", "B2"},
		{2, "B2", "B3"},
		{3, "B3", "SF"}, // last step ends at the final snapshot
	}
	for _, c := range cases {
		b, a, err := r.StepSnapshots(c.step)
		if err != nil || b != c.before || a != c.after {
			t.Errorf("step %d = (%q, %q, %v), want (%q, %q)", c.step, b, a, err, c.before, c.after)
		}
	}
	if _, _, err := r.StepSnapshots(4); err == nil {
		t.Error("step 4 does not exist")
	}
}
