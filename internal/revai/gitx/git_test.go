package gitx

import "testing"

func TestParseRemote(t *testing.T) {
	cases := map[string][3]string{
		"ssh://git@bb.example.com:7999/PROJ/repo.git": {"bb.example.com", "proj", "repo"},
		"https://bb.example.com/scm/proj/repo.git":    {"bb.example.com", "proj", "repo"},
		"https://user@bb.example.com/scm/proj/repo":   {"bb.example.com", "proj", "repo"},
		"git@bb.example.com:proj/repo.git":            {"bb.example.com", "proj", "repo"},
	}
	for url, want := range cases {
		h, p, r, err := ParseRemote(url)
		if err != nil || [3]string{h, p, r} != want {
			t.Errorf("%s: got %s %s %s %v, want %v", url, h, p, r, err, want)
		}
	}
	if _, _, _, err := ParseRemote("https://bb.example.com/repo"); err == nil {
		t.Error("expected an error for a URL without project/repo")
	}
}
