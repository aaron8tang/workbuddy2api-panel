package upstream

import (
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestAccountHWProfileStable 同账号多次取画像必须完全一致（画像漂移是风控信号）。
func TestAccountHWProfileStable(t *testing.T) {
	a1, c1, m1, ar1 := accountHWProfile("u-hw-1")
	for i := 0; i < 5; i++ {
		a2, c2, m2, ar2 := accountHWProfile("u-hw-1")
		if a1 != a2 || c1 != c2 || m1 != m2 || ar1 != ar2 {
			t.Fatalf("画像漂移：第 %d 次 (%s,%s,%s,%s) ≠ 首次 (%s,%s,%s,%s)",
				i, a2, c2, m2, ar2, a1, c1, m1, ar1)
		}
	}
}

// TestAccountHWProfileDiverse 多账号画像应足够分散：哈希选型的组合空间
// （6 OS × 8 CPU × 5 内存 = 240 组合）下小样本允许碰撞（生日界 ~10%@8），
// 断言「分布非退化」（≥3 种画像）而非「两两互异」；互异的强保证由
// machineId/sessionId 的 36 hex 派生承担（见 TestDesktopFingerprintUsesProfile）。
func TestAccountHWProfileDiverse(t *testing.T) {
	type profile struct{ os, cpu, mem, arch string }
	distinct := map[profile]bool{}
	for _, uid := range []string{"u1", "u2", "u3", "u4", "u5", "u6", "u7", "u8", "u9", "u10", "u11", "u12"} {
		o, c, m, ar := accountHWProfile(uid)
		distinct[profile{o, c, m, ar}] = true
	}
	if len(distinct) < 3 {
		t.Fatalf("12 个账号只有 %d 种画像，候选集过窄或派生退化", len(distinct))
	}
	// 真实账号池规模下画像两两互异的概率仍高：给出信息性计数（不失败）。
	t.Logf("12 个账号出现 %d 种画像", len(distinct))
}

// TestAccountHWProfileValid 画像值必须落在候选集内且自洽（osVersion 为真实
// Windows build 形态、核数/内存为数字、arch 恒 x64）。
func TestAccountHWProfileValid(t *testing.T) {
	validOS := map[string]bool{}
	for _, v := range hwOSVersion.values {
		validOS[v] = true
	}
	validCPU := map[string]bool{}
	for _, v := range hwCPUCores.values {
		validCPU[v] = true
	}
	validMem := map[string]bool{}
	for _, v := range hwMemoryGB.values {
		validMem[v] = true
	}
	for _, uid := range []string{"u1", "u2", "u3", "u-anon", "中国人"} {
		o, c, m, ar := accountHWProfile(uid)
		if !validOS[o] {
			t.Errorf("uid=%s osVersion=%q 不在候选集", uid, o)
		}
		if !validCPU[c] {
			t.Errorf("uid=%s cpuCores=%q 不在候选集", uid, c)
		}
		if !validMem[m] {
			t.Errorf("uid=%s memoryGB=%q 不在候选集", uid, m)
		}
		if ar != "x64" {
			t.Errorf("uid=%s arch=%q want x64", uid, ar)
		}
	}
	// 空 uid 走匿名默认（不随机化）。
	if o, c, m, ar := accountHWProfile(""); o != "10.0.26220" || c != "20" || m != "24" || ar != "x64" {
		t.Errorf("匿名默认画像 (%s,%s,%s,%s) 与改前常量不一致", o, c, m, ar)
	}
}

// TestDesktopFingerprintUsesProfile 端到端：desktopFingerprint 注入的是
// accountHWProfile 的值（不再是全体共享常量）。
func TestDesktopFingerprintUsesProfile(t *testing.T) {
	a := &auth.Auth{UID: "u-hw-e2e"}
	o, c, m, _ := accountHWProfile(a.UID)
	fp := desktopFingerprint(a)
	if fp["osVersion"] != o || fp["cpuCores"] != c || fp["memorySize"] != m {
		t.Errorf("指纹 (%v,%v,%v) ≠ 画像 (%s,%s,%s)",
			fp["osVersion"], fp["cpuCores"], fp["memorySize"], o, c, m)
	}
}

// TestMPEventBasePerAccountMachineID 小程序指纹 machineId 必须按账号派生
// （改前全体共享硬编码 UUID，是最强同机关联信号）。
func TestMPEventBasePerAccountMachineID(t *testing.T) {
	m1 := mpEventBase(&auth.Auth{UID: "u-mp-1"})["machineId"]
	m2 := mpEventBase(&auth.Auth{UID: "u-mp-2"})["machineId"]
	if m1 == m2 {
		t.Errorf("两账号 mp machineId 相同（%v）：仍是共享指纹", m1)
	}
	if m1 == "0655736a-607f-4d9d-b430-58176ee9a090" {
		t.Errorf("mp machineId 仍是改前硬编码 UUID")
	}
	// 同账号恒定。
	if again := mpEventBase(&auth.Auth{UID: "u-mp-1"})["machineId"]; again != m1 {
		t.Errorf("同账号 mp machineId 漂移：%v → %v", m1, again)
	}
}
