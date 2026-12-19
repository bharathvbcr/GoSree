package scoped

// Valid single-rule hatch.
func single() {
	//gosree:unsafe(SAFE001) pointer cast reviewed
	_ = 1
}

// Valid multi-rule hatch with optional spaces after comma.
func multi() {
	//gosree:unsafe(SAFE001, SAFE003) both reviewed
	_ = 1
}

// Legacy bare hatch whose reason starts with '(' remains a wildcard.
func legacyParenReason() {
	//gosree:unsafe (legacy) pointer cast reviewed
	_ = 1
}

// Multiple non-overlapping rule-scoped hatches on the same statement are allowed.
func nonOverlapping() {
	//gosree:unsafe(SAFE001) cast reviewed
	//gosree:unsafe(SAFE003) send reviewed
	_ = 1
}

// Overlapping rule-scoped hatches on the same statement are rejected as SAFE007.
func overlapping() {
	//gosree:unsafe(SAFE001,SAFE003) first
	//gosree:unsafe(SAFE003,BORROW002) second // want `SAFE007: //gosree:unsafe repeats a //gosree:unsafe that already covers overlapping rules on this code`
	_ = 1
}

// Rule-scoped hatch overlapping with a wildcard hatch on the same statement is rejected.
func overlappingWildcard() {
	//gosree:unsafe wildcard reason
	//gosree:unsafe(SAFE001) scoped reason // want `SAFE007: //gosree:unsafe repeats a //gosree:unsafe that already covers overlapping rules on this code`
	_ = 1
}

// Malformed rule-scoped hatches are reported as SAFE007 and have no effect.
func malformed() {
	//gosree:unsafe() empty list // want `SAFE007: //gosree:unsafe\(\) needs at least one rule name`
	_ = 1
	//gosree:unsafe(SAFE999) unknown rule // want `SAFE007: //gosree:unsafe\(SAFE999\) names unknown rule "SAFE999"`
	_ = 1
	//gosree:unsafe(SAFE001,SAFE001) duplicate rule // want `SAFE007: //gosree:unsafe\(SAFE001,SAFE001\) lists rule "SAFE001" more than once`
	_ = 1
	//gosree:unsafe(SAFE001,) trailing comma // want `SAFE007: //gosree:unsafe\(SAFE001,\) contains an empty rule name`
	_ = 1
	//gosree:unsafe(SAFE001 unclosed paren // want `SAFE007: //gosree:unsafe\(SAFE001 unclosed paren has a malformed rule list`
	_ = 1
	//gosree:unsafe(SAFE001)nospace // want `SAFE007: //gosree:unsafe\(SAFE001\)nospace has a malformed rule list`
	_ = 1
	//gosree:unsafe(SAFE001) // want `SAFE007: //gosree:unsafe needs a reason after the directive`
	_ = 1
}
