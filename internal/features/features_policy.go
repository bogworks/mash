//go:build policy

package features

// A build with the policy tag knows the policy feature, which no warning lists (ADR 0231).
func init() {
	Known = append(Known, "policy")
	Unlisted = append(Unlisted, "policy")
}
