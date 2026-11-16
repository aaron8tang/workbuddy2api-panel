package pool

import (
	"math"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// 余额估算扣减（EstimateModelCost）：上游缺 usage.credit 的成功调用按账本实测
// 单价折算消耗、只扣内存余额不写账本；无观测/免费观测不扣（宁缺毋滥，
// 收费风险由 floorBlocked 的目录倍率兜底承接）。

func almostEq(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestEstimateModelCostUsesAccountObservation(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCredits("u1", 1000, 0)
	// 实测单价 per1k=2.0：同时按实扣 2.0 → 扣 2，credits 998，frac 归 0。
	p.NoteModelCost("u1", "m", 2.0, 1000)
	if st, _ := p.Status("u1"); st.Credits != 998 {
		t.Fatalf("seed after real cost: credits=%d want 998", st.Credits)
	}
	est, applied := p.EstimateModelCost("u1", "m", 600) // 2.0/1k × 600 = 1.2
	if !applied || !almostEq(est, 1.2) {
		t.Fatalf("estimate=%v applied=%v want 1.2/true", est, applied)
	}
	// frac 0+1.2 → 整扣 1，余 0.2 继续累积。
	if st, _ := p.Status("u1"); st.Credits != 997 {
		t.Fatalf("credits=%d want 997", st.Credits)
	}
	// 账本不被估算污染：单价仍是实测 2.0/1k。
	p.mu.Lock()
	mc := p.byUID["u1"].modelCost["m"]
	p.mu.Unlock()
	if !almostEq(mc.CostPer1k, 2.0) || mc.Samples != 1 {
		t.Fatalf("ledger polluted: per1k=%v samples=%d", mc.CostPer1k, mc.Samples)
	}
}

func TestEstimateModelCostFallsBackToSharedObservation(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetCredits("u1", 1000, 0)
	p.SetCredits("u2", 1000, 0)
	p.NoteModelCost("u1", "m", 2.0, 1000) // u1 实测 per1k=2.0
	est, applied := p.EstimateModelCost("u2", "m", 500)
	if !applied || !almostEq(est, 1.0) {
		t.Fatalf("estimate=%v applied=%v want 1.0/true", est, applied)
	}
	if st, _ := p.Status("u2"); st.Credits != 999 {
		t.Fatalf("u2 credits=%d want 999", st.Credits)
	}
}

func TestEstimateModelCostNoObservationNoDeduct(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCredits("u1", 1000, 0)
	if est, applied := p.EstimateModelCost("u1", "unknown-model", 600); applied || est != 0 {
		t.Fatalf("no-observation must not deduct: est=%v applied=%v", est, applied)
	}
	// 免费模型实测（per1k=0）→ 估算为 0，同样不扣。
	p.NoteModelCost("u1", "free", 0, 1000)
	if _, applied := p.EstimateModelCost("u1", "free", 600); applied {
		t.Fatal("free model observation must not deduct")
	}
	if st, _ := p.Status("u1"); st.Credits != 1000 {
		t.Fatalf("credits=%d want 1000 (untouched)", st.Credits)
	}
	// 非法参数：tokens<=0 / 空 model / 空 uid 全部 no-op。
	if _, applied := p.EstimateModelCost("u1", "m", 0); applied {
		t.Fatal("tokens<=0 must be no-op")
	}
	if _, applied := p.EstimateModelCost("u1", "", 600); applied {
		t.Fatal("empty model must be no-op")
	}
	if _, applied := p.EstimateModelCost("", "m", 600); applied {
		t.Fatal("empty uid must be no-op")
	}
}

func TestEstimateModelCostClampsAtZero(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCredits("u1", 3, 0)
	p.NoteModelCost("u1", "m", 50.0, 100) // per1k=500，注意实测已把余额扣到 0
	if st, _ := p.Status("u1"); st.Credits != 0 {
		t.Fatalf("seed credits=%d want 0", st.Credits)
	}
	// 扣穿不产生负余额。
	if _, applied := p.EstimateModelCost("u1", "m", 100); applied {
		t.Fatal("zero balance: nothing left to deduct, applied should be false")
	}
	if st, _ := p.Status("u1"); st.Credits != 0 {
		t.Fatalf("credits=%d want 0", st.Credits)
	}
}
