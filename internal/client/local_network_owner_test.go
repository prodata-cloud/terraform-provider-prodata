package client

import "testing"

func TestLocalNetworkOwnedBy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		projectID  int64
		projectTag string
		want       bool
	}{
		{"the tag of the owner", 102, "beta-102", true},
		{"the owner renamed: the number is the same", 102, "old-name-102", true},
		{"spaces around the number", 102, "beta- 102 ", true},
		{"a tag that is only the number", 102, "102", true},
		{"another project", 101, "beta-102", false},
		{"the answer names no owner", 0, "beta-102", true},
		{"the answer names no owner and the tag has no number", 0, "beta", true},
		{"a tag without a number", 102, "beta", false},
		{"an empty tag", 102, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			network := LocalNetwork{ProjectID: tc.projectID}
			if got := network.OwnedBy(tc.projectTag); got != tc.want {
				t.Errorf("OwnedBy(%q) with projectId %d = %v, want %v", tc.projectTag, tc.projectID, got, tc.want)
			}
		})
	}
}
