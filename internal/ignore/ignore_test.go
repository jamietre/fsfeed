package ignore

import (
	"testing"

	"github.com/jamietre/fsfeed/internal/config"
)

func TestMatcher(t *testing.T) {
	m := New(config.DefaultIgnoreDirs, []string{"*.tmp", "*_exiftool_tmp"})
	for _, d := range []string{"@eaDir", "#recycle", ".SynologyWorkingDirectory"} {
		if !m.Dir(d) {
			t.Errorf("%s should be ignored", d)
		}
	}
	for _, d := range []string{"eaDir", "2024", "@eaDir2"} {
		if m.Dir(d) {
			t.Errorf("%s should not be ignored", d)
		}
	}
	if !m.File("a.tmp") || !m.File("IMG_1.jpg_exiftool_tmp") {
		t.Error("globs should match")
	}
	if m.File("IMG_1.jpg") {
		t.Error("IMG_1.jpg should not be ignored")
	}
	if New(nil, nil).Dir("@eaDir") {
		t.Error("an empty list ignores nothing")
	}
}
