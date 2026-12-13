package cursor

import "testing"

func TestRoundTrip(t *testing.T) {
	run := NewRunID()
	if len(run) != 8 {
		t.Fatalf("run id %q", run)
	}
	if NewRunID() == run {
		t.Fatal("run ids should differ")
	}
	r, s, err := Parse(Format(run, 18234))
	if err != nil || r != run || s != 18234 {
		t.Fatalf("got %q %d %v", r, s, err)
	}
}

func TestMalformed(t *testing.T) {
	for _, c := range []string{"", "abc", ".5", "abc.", "abc.-1", "abc.x", "a.b.3", "abc.1.2"} {
		if _, _, err := Parse(c); err == nil {
			t.Errorf("%q should be malformed", c)
		}
	}
}
