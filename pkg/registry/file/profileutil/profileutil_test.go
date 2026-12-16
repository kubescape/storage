package profileutil

import "testing"

func TestSplitProfileName(t *testing.T) {
	tests := []struct {
		in, name, suffix string
	}{
		{"replicaset-nginx-1234", "replicaset-nginx", "1234"},
		{"nohyphen", "nohyphen", ""},
		{"trailing-", "trailing", ""},
		{"", "", ""},
	}
	for _, tt := range tests {
		name, suffix := SplitProfileName(tt.in)
		if name != tt.name || suffix != tt.suffix {
			t.Errorf("SplitProfileName(%q) = (%q, %q), want (%q, %q)", tt.in, name, suffix, tt.name, tt.suffix)
		}
	}
}
