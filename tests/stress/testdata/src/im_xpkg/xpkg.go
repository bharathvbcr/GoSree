// Package im_xpkg attacks imm types and package variables of another package.
package im_xpkg

import "im_xpkg/sub"

// Promoted exported field of an unexported embedded struct: sub.Config is now rejected as imm at declaration.
func promotedField(c *sub.Config) {
	c.Port = 1
}

// Promoted pointer method of the embedded struct, called from another package.
func promotedMethod(c *sub.Config) {
	c.SetPort(2)
}

// Another package's exported variable written here: reported at the write site in the importing package.
func writeOtherGlobal() {
	sub.Global = 1 // HIT(SAFE006)
}

func writeOtherMap() {
	sub.Table["b"] = 2 // HIT(SAFE006)
}
