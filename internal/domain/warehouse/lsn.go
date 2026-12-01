package warehouse

import "strconv"

// LSN ordering helpers.
//
// PostgreSQL log sequence numbers are rendered as two 32-bit hex words
// separated by a slash, e.g. "0/16B3748" or "72/6DB940E0". They must be
// compared numerically, not lexicographically: "0/9" < "0/A" < "0/10" even
// though a string comparison orders them differently. Every durability
// decision in the CDC pipeline (which LSN may be confirmed to PostgreSQL)
// goes through these helpers so that confirmed positions never jump ahead
// of landed data.

// ParseLSN converts a pg_lsn text value into its 64-bit byte offset.
// An empty or malformed value parses to 0; callers treat "0/0" as the
// beginning of the WAL stream.
func ParseLSN(lsn string) uint64 {
	if lsn == "" {
		return 0
	}
	// Find the last slash: the high word may itself be larger than one hex
	// digit, e.g. "1A2B/3C4D5E6F".
	slash := -1
	for i := len(lsn) - 1; i >= 0; i-- {
		if lsn[i] == '/' {
			slash = i
			break
		}
	}
	if slash < 0 {
		v, _ := strconv.ParseUint(lsn, 16, 64)
		return v
	}
	hi, _ := strconv.ParseUint(lsn[:slash], 16, 64)
	lo, _ := strconv.ParseUint(lsn[slash+1:], 16, 64)
	return (hi << 32) | lo
}

// CompareLSN returns -1, 0 or 1 like strings.Compare, but numerically.
func CompareLSN(a, b string) int {
	va, vb := ParseLSN(a), ParseLSN(b)
	switch {
	case va < vb:
		return -1
	case va > vb:
		return 1
	default:
		return 0
	}
}

// MinLSN returns the numerically smaller of two LSN strings. Empty values
// are treated as the beginning of the stream ("0/0").
func MinLSN(a, b string) string {
	if CompareLSN(a, b) <= 0 {
		return a
	}
	return b
}

// MaxLSN returns the numerically larger of two LSN strings.
func MaxLSN(a, b string) string {
	if CompareLSN(a, b) >= 0 {
		return a
	}
	return b
}
