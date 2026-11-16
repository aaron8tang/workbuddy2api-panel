package upstream

// hasmodel_test.go HasModel 域目录快照判存测试：rates/base 落桶即命中、
// 倍率与牌价全空的模型不落桶（已知盲区）、域间隔离、空快照恒 false。
import "testing"

func TestHasModel(t *testing.T) {
	c := &Client{}
	// 空快照（该域从未探测）恒 false——调用方回退「cn 优先」老行为的依据。
	if c.HasModel("cn", "glm-5.3") {
		t.Fatal("空快照不应命中")
	}
	c.storeModelRates("cn", []ModelInfo{
		{ID: "glm-5.3", Credits: "1"}, // 有牌价 → rates/base 双桶落
		{ID: "promo-m", PromoFactor: fPtr(0), PromoCredits: "0", Credits: "2"},
		{ID: "free-m"}, // 倍率与牌价全空 → 不落桶（盲区）
	})
	if !c.HasModel("cn", "glm-5.3") {
		t.Fatal("rates/base 落桶模型应命中")
	}
	if !c.HasModel("cn", "promo-m") {
		t.Fatal("优惠价模型应命中（base 桶有牌价）")
	}
	if c.HasModel("cn", "free-m") {
		t.Fatal("倍率与牌价全空的模型不落桶（已知盲区，此处如实断言现状）")
	}
	// 域隔离：cn 快照不代表 global。
	if c.HasModel("global", "glm-5.3") {
		t.Fatal("global 域不应命中 cn 快照条目")
	}
}

func strPtr(s string) *string { return &s }

func fPtr(f float64) *float64 { return &f }
