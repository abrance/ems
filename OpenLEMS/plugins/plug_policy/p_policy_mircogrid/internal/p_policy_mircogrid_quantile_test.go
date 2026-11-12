package internal

import (
	"testing"

	"s_forecast"
)

// 有 q0.9 时取分位序列，不再用点预测（点预测≈中位数，卡上限会偏乐观）。
func TestPickQuantilePrefersUpper(t *testing.T) {
	item := &s_forecast.SForecastItem{
		Point:     []float64{100, 110, 120},
		Quantiles: map[string][]float64{demandQuantileKey: {140, 150, 160}},
	}
	got := pickQuantile(item, demandQuantileKey)
	if len(got) != 3 || got[0] != 140 || got[2] != 160 {
		t.Errorf("应取 q0.9 序列，got %v", got)
	}
}

// 服务端未返回该分位（或返回空）时回退点预测，不能返回 nil 把预测整条停掉。
func TestPickQuantileFallsBackToPoint(t *testing.T) {
	point := []float64{100, 110}

	for name, item := range map[string]*s_forecast.SForecastItem{
		"无分位":   {Point: point},
		"分位为空":  {Point: point, Quantiles: map[string][]float64{demandQuantileKey: {}}},
		"仅其他分位": {Point: point, Quantiles: map[string][]float64{"0.5": {1, 2}}},
	} {
		got := pickQuantile(item, demandQuantileKey)
		if len(got) != len(point) || got[0] != point[0] {
			t.Errorf("%s：应回退点预测，got %v", name, got)
		}
	}

	if got := pickQuantile(nil, demandQuantileKey); got != nil {
		t.Errorf("item 为 nil 时应返回 nil，got %v", got)
	}
}
