package warehouse

import "testing"

func TestParseLSN(t *testing.T) {
	tests := []struct {
		lsn  string
		want uint64
	}{
		{"", 0},
		{"0/0", 0},
		{"0/1", 1},
		{"0/10", 16},
		{"0/A", 10},
		{"1/0", 1 << 32},
		{"72/6DB940E0", (0x72 << 32) | 0x6DB940E0},
		{"1A2B/3C4D5E6F", (0x1A2B << 32) | 0x3C4D5E6F},
	}
	for _, tt := range tests {
		if got := ParseLSN(tt.lsn); got != tt.want {
			t.Errorf("ParseLSN(%q) = %d, want %d", tt.lsn, got, tt.want)
		}
	}
}

func TestCompareLSN(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"0/0", "0/0", 0},
		{"0/9", "0/A", -1}, // numeric, not lexicographic
		{"0/A", "0/9", 1},  // 10 > 9
		{"0/10", "0/9", 1}, // 16 > 9 even though "10" < "9" as text
		{"0/FFFFFFFF", "1/0", -1},
		{"1/0", "0/FFFFFFFF", 1},
		{"72/6DB940E0", "72/6DB940E0", 0},
	}
	for _, tt := range tests {
		if got := CompareLSN(tt.a, tt.b); got != tt.want {
			t.Errorf("CompareLSN(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestMinMaxLSN(t *testing.T) {
	if got := MinLSN("0/A", "0/9"); got != "0/9" {
		t.Errorf("MinLSN = %q, want 0/9", got)
	}
	if got := MaxLSN("0/A", "0/9"); got != "0/A" {
		t.Errorf("MaxLSN = %q, want 0/A", got)
	}
	if got := MinLSN("0/1", "0/1"); got != "0/1" {
		t.Errorf("MinLSN equal = %q, want 0/1", got)
	}
}
