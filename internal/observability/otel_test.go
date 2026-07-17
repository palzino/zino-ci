package observability

import "testing"

func TestNormalizeOTLPEndpoint(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"http://192.168.0.243:4319", "192.168.0.243:4319"},
		{"https://collector:4318", "collector:4318"},
		{"192.168.0.243:4319", "192.168.0.243:4319"},
		{"", ""},
	}

	for _, tc := range tests {
		if got := normalizeOTLPEndpoint(tc.in); got != tc.want {
			t.Fatalf("normalizeOTLPEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
