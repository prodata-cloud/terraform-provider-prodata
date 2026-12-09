package resources

import "testing"

func TestK8sVersionStepAllowed(t *testing.T) {
	tests := []struct {
		from, to string
		want     bool
	}{
		{"v1.31.4", "v1.31.5", true},
		{"v1.31.4", "v1.31.4", true},
		{"v1.31.4", "v1.32.0", true},
		{"1.31", "1.32.1", true},
		{"v1.31.4", "v1.31.3", false},
		{"v1.31.4", "v1.33.0", false},
		{"v1.31.4", "v1.30.9", false},
		{"v1.31.4", "v2.0.0", false},
		{"v1.31.4", "latest", true},
	}
	for _, tt := range tests {
		if got := k8sVersionStepAllowed(tt.from, tt.to); got != tt.want {
			t.Errorf("k8sVersionStepAllowed(%q, %q) = %v, want %v", tt.from, tt.to, got, tt.want)
		}
	}
}
