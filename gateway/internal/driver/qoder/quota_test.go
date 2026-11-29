//go:build linux

package qoder

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// qoderUsageZero is a representative real PTY capture for a free account: the
// CLI separates labels with cursor-position escapes rather than literal
// spaces, and the panel is wrapped in SGR/OSC noise.
const qoderUsageZero = "\x1b[8m\x1b[?u\x1b]11;?\x1b\\\x1b[>q\x1b[2K\r\x1b[0m\x1b]0;\u25c7 Qoder CLI | Ready\x07" +
	"\x1b[2G\x1b[1mQoder\x1b[22m \x1b[1mCLI\x1b[22m \x1b[2m\u00b7\x1b[22m \x1b[1mUsage\x1b[22m \x1b[1mStatus\x1b[22m\r\n" +
	"\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\u2500\r\n" +
	"\x1b[3GAPI\x1b[7Gquota\x1b[13Gand\x1b[17Gsession\x1b[25Gtoken\x1b[31Gusage\x1b[37Gfor\x1b[41Gthe\x1b[45Gcurrent\x1b[53Gconversation.\r\n\r\n" +
	"\x1b[3GQoder\x1b[9GPlan\x1b[29G:\x1b[31GFree\r\n" +
	"\x1b[3GPlan\x1b[8GExpires\x1b[16GAt\x1b[29G:\x1b[31GN/A\r\n" +
	"\x1b[3GPlan\x1b[8GCredits\x1b[16GUsed\x1b[29G:\x1b[31G0/0\r\n" +
	"\x1b[3GAdd-on\x1b[10GCredits\x1b[18GUsed\x1b[29G:\x1b[31G0/200\r\n" +
	"\x1b[3GOrg\x1b[7GResource\x1b[16GPackage\x1b[29G:\x1b[31GN/A\r\n" +
	"\x1b[3GTotal\x1b[9GDuration\x1b[18G(API)\x1b[29G:\x1b[31G0.0s\r\n" +
	"\x1b[3GTotal\x1b[9GCode\x1b[14GChanges\x1b[29G:\x1b[31G0\x1b[33Glines\x1b[39Gadded,\x1b[46G0\x1b[48Glines\x1b[54Gremoved\r\n\r\n" +
	"\x1b[2G\x1b[3mTab/\u2190\u2192\x1b[23m\x1b[9G\x1b[3mswitch\x1b[23m\x1b[16G\x1b[3m\u00b7\x1b[23m\x1b[18G\x1b[3mEsc\x1b[23m\x1b[22G\x1b[3mback\x1b[23m\r\n\x1b[0m"

// qoderUsageActive is a paid plan capture with active credits and an org
// resource package.
const qoderUsageActive = "\x1b[2G\x1b[1mQoder\x1b[22m \x1b[1mCLI\x1b[22m \x1b[2m\u00b7\x1b[22m \x1b[1mUsage\x1b[22m \x1b[1mStatus\x1b[22m\r\n" +
	"\x1b[3GQoder\x1b[9GPlan\x1b[29G:\x1b[31GPro\x1b[K\r\n" +
	"\x1b[3GPlan\x1b[8GExpires\x1b[16GAt\x1b[29G:\x1b[31G2027-03-01\x1b[K\r\n" +
	"\x1b[3GPlan\x1b[8GCredits\x1b[16GUsed\x1b[29G:\x1b[31G45/500\x1b[K\r\n" +
	"\x1b[3GAdd-on\x1b[10GCredits\x1b[18GUsed\x1b[29G:\x1b[31G20/200\x1b[K\r\n" +
	"\x1b[3GOrg\x1b[7GResource\x1b[16GPackage\x1b[29G:\x1b[31GEnterprise 50,000 credits\x1b[K\r\n" +
	"\x1b[3GTotal\x1b[9GCode\x1b[14GChanges\x1b[29G:\x1b[31G12\x1b[33Glines\x1b[39Gadded\r\n" +
	"\x1b[2G\x1b[3mTab/\u2190\u2192\x1b[23m\x1b[9G\x1b[3mswitch\x1b[23m\x1b[16G\x1b[3m\u00b7\x1b[23m\x1b[18G\x1b[3mEsc\x1b[23m\x1b[22G\x1b[3mback\x1b[23m\r\n"

func TestStripANSI(t *testing.T) {
	clean := stripANSI(qoderUsageZero)
	if strings.ContainsRune(clean, 0x1b) {
		t.Fatalf("stripANSI left ESC bytes: %q", clean)
	}
	if !strings.Contains(clean, "Add-on Credits Used") {
		t.Fatalf("stripANSI lost label: %q", clean)
	}
}

func TestParseQoderUsageFreePlan(t *testing.T) {
	q, err := parseQoderUsage(qoderUsageZero)
	if err != nil {
		t.Fatalf("parseQoderUsage: %v", err)
	}
	if q.Plan != "Free" {
		t.Fatalf("plan = %q", q.Plan)
	}
	if len(q.Buckets) != 2 {
		t.Fatalf("buckets = %d: %+v", len(q.Buckets), q.Buckets)
	}
	plan := q.Buckets[0]
	if plan.ID != "plan-credits" || plan.Label != "套餐额度" || plan.Window != "plan" {
		t.Fatalf("plan bucket = %+v", plan)
	}
	if plan.Used == nil || *plan.Used != 0 || plan.Limit == nil || *plan.Limit != 0 || plan.Remaining == nil || *plan.Remaining != 0 {
		t.Fatalf("plan amounts = %+v", plan)
	}
	if plan.RemainingFraction != nil {
		t.Fatalf("0/0 plan must not report a fraction: %v", *plan.RemainingFraction)
	}
	if plan.Detail != "" {
		t.Fatalf("N/A expiry must not create detail: %q", plan.Detail)
	}
	addon := q.Buckets[1]
	if addon.ID != "addon-credits" || addon.Label != "加量额度" || addon.Window != "addon" {
		t.Fatalf("addon bucket = %+v", addon)
	}
	if addon.Used == nil || *addon.Used != 0 || addon.Limit == nil || *addon.Limit != 200 || addon.Remaining == nil || *addon.Remaining != 200 {
		t.Fatalf("addon amounts = %+v", addon)
	}
	if addon.RemainingFraction == nil || *addon.RemainingFraction != 1 {
		t.Fatalf("addon fraction = %v", addon.RemainingFraction)
	}
	if addon.Unit != "credits" || plan.Unit != "credits" {
		t.Fatalf("units = %q %q", plan.Unit, addon.Unit)
	}
}

func TestParseQoderUsageActiveCredits(t *testing.T) {
	q, err := parseQoderUsage(qoderUsageActive)
	if err != nil {
		t.Fatalf("parseQoderUsage: %v", err)
	}
	if q.Plan != "Pro" {
		t.Fatalf("plan = %q", q.Plan)
	}
	if len(q.Buckets) != 3 {
		t.Fatalf("buckets = %d: %+v", len(q.Buckets), q.Buckets)
	}
	plan := q.Buckets[0]
	if *plan.Used != 45 || *plan.Limit != 500 || *plan.Remaining != 455 {
		t.Fatalf("plan amounts = used:%v limit:%v remaining:%v", *plan.Used, *plan.Limit, *plan.Remaining)
	}
	if plan.RemainingFraction == nil || *plan.RemainingFraction < 0.909 || *plan.RemainingFraction > 0.911 {
		t.Fatalf("plan fraction = %v", plan.RemainingFraction)
	}
	if plan.Detail != "2027-03-01" {
		t.Fatalf("plan detail = %q", plan.Detail)
	}
	addon := q.Buckets[1]
	if *addon.Used != 20 || *addon.Limit != 200 || *addon.Remaining != 180 {
		t.Fatalf("addon amounts = %+v", addon)
	}
	org := q.Buckets[2]
	if org.ID != "org-resource-package" || !strings.Contains(org.Detail, "Enterprise") {
		t.Fatalf("org bucket = %+v", org)
	}
}

func TestParseQoderUsageRejectsGarbage(t *testing.T) {
	if _, err := parseQoderUsage("\x1b[2Jnot a usage panel"); err == nil {
		t.Fatal("expected parse error")
	}
}

// TestQueryQuotaThroughPTY exercises the full PTY launch path with a shell
// stand-in for qodercli.
func TestQueryQuotaThroughPTY(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "usage.txt")
	if err := os.WriteFile(payload, []byte(qoderUsageZero), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-qodercli")
	script := "#!/bin/sh\ncat " + shellQuote(payload) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := New(Config{Bin: bin})
	quota, err := d.QueryQuota(context.Background())
	if err != nil {
		t.Fatalf("QueryQuota: %v", err)
	}
	if quota.DriverID != DriverID || quota.Name != "Qoder CLI" || !quota.Supported {
		t.Fatalf("quota header = %+v", quota)
	}
	if quota.Plan != "Free" || len(quota.Buckets) != 2 {
		t.Fatalf("quota = %+v", quota)
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
