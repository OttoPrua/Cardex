package runner

import (
	"fmt"
	"strings"
)

// Grok approval modes for unattended launches. The empty mode keeps the
// built-in behavior: --permission-mode auto with no extra rules, so commands
// the grok classifier will not approve fail the headless run.
const (
	GrokApprovalDefault   = ""          // 现状：只用 --permission-mode auto。
	GrokApprovalAllowlist = "allowlist" // 追加 --allow 规则；规则外的命令仍交给 auto 分类器。
	GrokApprovalAlways    = "always"    // 追加 --always-approve；所有工具调用自动批准。
)

// GrokApproval is the operator-chosen approval policy for one grok launch.
// Deny rules are allowed in every mode and are always enforced by grok.
type GrokApproval struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// Validate rejects unknown modes and rules that could be read as flags or
// that span lines. allowlist needs at least one allow rule; allow rules are
// meaningless outside allowlist and are rejected so a typo does not silently
// change nothing.
func (a GrokApproval) Validate() error {
	switch a.Mode {
	case GrokApprovalDefault, GrokApprovalAllowlist, GrokApprovalAlways:
	default:
		return fmt.Errorf("grok approval: unknown mode %q (want \"\", %q, or %q)", a.Mode, GrokApprovalAllowlist, GrokApprovalAlways)
	}
	if a.Mode == GrokApprovalAllowlist && len(a.Allow) == 0 {
		return fmt.Errorf("grok approval: mode %q needs at least one allow rule", GrokApprovalAllowlist)
	}
	if a.Mode != GrokApprovalAllowlist && len(a.Allow) > 0 {
		return fmt.Errorf("grok approval: allow rules only apply in mode %q", GrokApprovalAllowlist)
	}
	for _, list := range [][]string{a.Allow, a.Deny} {
		for _, rule := range list {
			if err := validGrokRule(rule); err != nil {
				return err
			}
		}
	}
	return nil
}

func validGrokRule(rule string) error {
	r := strings.TrimSpace(rule)
	switch {
	case r == "":
		return fmt.Errorf("grok approval: empty rule")
	case r != rule:
		return fmt.Errorf("grok approval: rule %q has surrounding space", rule)
	case strings.HasPrefix(r, "-"):
		return fmt.Errorf("grok approval: rule %q looks like a flag", rule)
	case strings.ContainsAny(r, "\r\n\x00"):
		return fmt.Errorf("grok approval: rule %q spans lines", rule)
	}
	return nil
}

// args returns the extra grok argv for this policy. Call Validate first.
func (a GrokApproval) args() []string {
	var out []string
	if a.Mode == GrokApprovalAlways {
		out = append(out, "--always-approve")
	}
	for _, rule := range a.Allow {
		out = append(out, "--allow", rule)
	}
	for _, rule := range a.Deny {
		out = append(out, "--deny", rule)
	}
	return out
}
