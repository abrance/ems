package internal

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"testing"

	"common/c_enum"
)

// 本文件用仓库内真实数据跑 2026-09 窗口的需量控制验收。
//
// 数据口径：
//   - 负荷：gd_metric.csv 的 typeId=23（系统负荷，MW）
//   - 电价：gd_metric.csv 的 typeId=21（日前价，元/兆瓦时）
//   - 预测：tools/price-backtest/fixtures/load_q09_2026-09.csv（TimesFM q0.9）
//
// 缺文件时跳过，不在无数据环境下失败。

const (
	gdMetricRelPath = "OpenLEMS/application/internal/logic/gdmetric/out/gd_metric.csv"
	q09RelPath      = "tools/price-backtest/fixtures/load_q09_2026-09.csv"

	gdTypeLoad     = 23
	gdTypeDayAhead = 21
)

// repoRoot 向上找含 go.work 的目录（OpenLEMS），再返回其父目录（仓库根）。
// 两个都返回，调用方按顺序探测候选路径。
func repoRoot(t *testing.T) []string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("无法定位源文件路径")
	}
	dir := filepath.Dir(file)
	for i := 0; i < 12; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return []string{filepath.Dir(dir), dir}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Skip("未找到仓库根（go.work）")
	return nil
}

// locate 在候选根目录中找第一个存在的文件。
func locate(t *testing.T, roots []string, rel string) string {
	t.Helper()
	for _, r := range roots {
		p := filepath.Join(r, rel)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Skipf("缺数据文件 %s（已探测 %v）", rel, roots)
	return ""
}

// gdSeries 从 gd_metric.csv 取指定 typeId 的「日期 HH:MM」→ 值。
func gdSeries(t *testing.T, path string, typeId int, fromDate, toDate string) map[string]float64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Skipf("缺数据文件 %s", path)
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatalf("解析 %s: %v", path, err)
	}

	out := make(map[string]float64, len(rows))
	for i, row := range rows {
		if i == 0 || len(row) < 7 {
			continue
		}
		date := row[1]
		if date < fromDate || date > toDate {
			continue
		}
		id, err := strconv.Atoi(row[3])
		if err != nil || id != typeId {
			continue
		}
		v, err := strconv.ParseFloat(row[6], 64)
		if err != nil {
			continue
		}
		out[date+" "+row[2][:5]] = v
	}
	if len(out) == 0 {
		t.Skipf("%s 中无 typeId=%d 在 %s~%s 的数据", path, typeId, fromDate, toDate)
	}
	return out
}

// q09Series 读 TimesFM q0.9 导出（ISO 时间戳,值）。
func q09Series(t *testing.T, path string) map[string]float64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Skipf("缺 q0.9 文件 %s", path)
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatalf("解析 %s: %v", path, err)
	}

	out := make(map[string]float64, len(rows))
	for i, row := range rows {
		if i == 0 || len(row) < 2 {
			continue
		}
		ts := row[0]
		if len(ts) < 16 {
			continue
		}
		v, err := strconv.ParseFloat(row[1], 64)
		if err != nil {
			continue
		}
		out[ts[0:10]+" "+ts[11:16]] = v
	}
	return out
}

// priceTypeProxy 用当日日前价的相对分位映射电价类型。
//
// 真实链路用价格配置表分段；这里没有那张表，用分位做代理，
// 只为让 TOU 基础动作在真实价格形状下运行，不影响三项指标的计数口径。
func priceTypeProxy(day []float64, i int) (c_enum.EPriceType, float64) {
	p := day[i]
	sorted := append([]float64(nil), day...)
	sort.Float64s(sorted)
	rank := 0
	for _, v := range sorted {
		if v < p {
			rank++
		}
	}
	ratio := float64(rank) / float64(len(sorted))
	switch {
	case ratio <= 0.30:
		return c_enum.EPriceTypeValley, p / 1000 // 元/兆瓦时 → 元/kWh
	case ratio >= 0.95:
		return c_enum.EPriceTypeSharp, p / 1000
	case ratio >= 0.80:
		return c_enum.EPriceTypePeak, p / 1000
	default:
		return c_enum.EPriceTypeFlat, p / 1000
	}
}

// alignForecast 构造第 i 点决策时可见的未来 horizon 点预测。
// q09[key[j]] 是模型对 j 点的 q0.9，所以 i 点看到的未来是 j=i+1..i+h。
// 把 q09[key[i]] 当预测是错的：那是当前点的后验，等于偷看答案。
func alignForecast(keys []string, q09 map[string]float64, horizon int) [][]float64 {
	out := make([][]float64, len(keys))
	for i := range keys {
		seq := make([]float64, 0, horizon)
		for j := i + 1; j <= i+horizon && j < len(keys); j++ {
			v, ok := q09[keys[j]]
			if !ok {
				break
			}
			seq = append(seq, v)
		}
		if len(seq) > 0 {
			out[i] = seq
		}
	}
	return out
}

// realData2026_09 装载 2026-09 窗口的点位与预测序列。
func realData2026_09(t *testing.T) (points []SBacktestPoint, forecast [][]float64, q09 map[string]float64, load map[string]float64, keys []string) {
	t.Helper()
	roots := repoRoot(t)
	csvPath := locate(t, roots, gdMetricRelPath)
	load = gdSeries(t, csvPath, gdTypeLoad, "2026-09-01", "2026-09-30")
	price := gdSeries(t, csvPath, gdTypeDayAhead, "2026-09-01", "2026-09-30")
	q09 = q09Series(t, locate(t, roots, q09RelPath))

	for k := range load {
		if _, ok := price[k]; ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) < 96*28 {
		t.Skipf("可用对齐点数 %d 太少，跳过", len(keys))
	}

	prices := make([]float64, 0, len(keys))
	points = make([]SBacktestPoint, 0, len(keys))
	for i, k := range keys {
		points = append(points, SBacktestPoint{
			Timestamp: int64(i+1) * btStepMs,
			LoadKW:    load[k],
			Price:     price[k] / 1000,
		})
		prices = append(prices, price[k])
	}
	// 按日切分做分位映射（96 点/天）
	for d := 0; d*96 < len(points); d++ {
		lo, hi := d*96, (d+1)*96
		if hi > len(points) {
			hi = len(points)
		}
		day := prices[lo:hi]
		for i := lo; i < hi; i++ {
			pt, p := priceTypeProxy(day, i-lo)
			points[i].PriceType, points[i].Price = pt, p
		}
	}
	forecast = alignForecast(keys, q09, 4)
	return points, forecast, q09, load, keys
}

// batteryCase 电池配置档位（按需量目标的倍数表达，避免硬编码绝对容量）。
type batteryCase struct {
	name     string
	power    float64 // 额定功率 / 需量目标
	capacity float64 // 额定容量 / 需量目标
}

var batteryCases = []batteryCase{
	{"0.2P/0.8E", 0.2, 0.8},
	{"0.1P/1.0E", 0.1, 1.0},
	{"0.1P/3.0E", 0.1, 3.0},
	{"0.3P/3.0E", 0.3, 3.0},
}

// TestRealDataDemand2026_09 2026-09 窗口：改前（纯实时）vs 改后（q0.9 预测型）三项指标。
func TestRealDataDemand2026_09(t *testing.T) {
	points, forecast, q09, load, keys := realData2026_09(t)

	loads := make([]float64, len(points))
	for i := range points {
		loads[i] = points[i].LoadKW
	}
	sort.Float64s(loads)
	target := loads[int(float64(len(loads))*0.95)]

	// q0.9 覆盖率：实际负荷 ≤ q0.9 的点占比
	var covered, present int
	for _, k := range keys {
		v, ok := q09[k]
		if !ok {
			continue
		}
		present++
		if load[k] <= v {
			covered++
		}
	}

	fmt.Printf("\n=== 2026-09 需量控制回测（对齐点 %d，需量目标 %.0f kW = 负荷 P95）===\n", len(points), target)
	fmt.Printf("q0.9 覆盖率 %.1f%% (%d/%d，缺 %d 点)\n\n",
		100*float64(covered)/float64(present), covered, present, len(keys)-present)

	fmt.Printf("%-11s %-22s %6s %6s %6s %10s\n", "电池配置", "算法", "超限", "削峰", "漏报", "最大需量")
	for _, bc := range batteryCases {
		bat := SBacktestBattery{
			RatedPowerKW: target * bc.power,
			CapacityKWh:  target * bc.capacity,
			SocMinRatio:  0.10,
			SocMaxRatio:  0.95,
			Soc0Ratio:    0.50,
			ChargeEff:    0.95,
			DischargeEff: 0.95,
		}
		cfg := SBacktestConfig{Battery: bat, DemandTarget: target, DemandPrice: 40, ForecastHorizon: 4}
		realtime := findAlgo(t, points, cfg, "tou-rule+demand")
		withQ09 := findAlgo(t, points, SBacktestConfig{
			Battery: bat, DemandTarget: target, DemandPrice: 40,
			ForecastHorizon: 4, Forecast: forecast,
		}, "tou-rule+demand+forecast")

		for _, r := range []SBacktestResult{realtime, withQ09} {
			fmt.Printf("%-11s %-22s %6d %6d %6d %10.0f\n",
				bc.name, r.Algorithm, r.OverLimitPoints, r.ShaveTriggers, r.ForecastMiss, r.Savings.ActualMaxDemand)
		}
		fmt.Printf("%-11s %-22s %+6d %+6d %+6d %+10.0f\n", "", "Δ 预测-实时",
			withQ09.OverLimitPoints-realtime.OverLimitPoints,
			withQ09.ShaveTriggers-realtime.ShaveTriggers,
			withQ09.ForecastMiss-realtime.ForecastMiss,
			withQ09.Savings.ActualMaxDemand-realtime.Savings.ActualMaxDemand)
	}
	fmt.Println()

	// 结构性断言（不依赖电池配置）：idle 不动作，超限点最多
	idle := findAlgo(t, points, SBacktestConfig{Battery: SBacktestBattery{
		RatedPowerKW: target * 0.2, CapacityKWh: target * 0.8,
		SocMinRatio: 0.1, SocMaxRatio: 0.95, Soc0Ratio: 0.5,
	}, DemandTarget: target}, "idle")
	if idle.OverLimitPoints == 0 {
		t.Error("idle 应有超限点")
	}
	if idle.ShaveTriggers != 0 || idle.ForecastMiss != 0 {
		t.Errorf("idle 不应有削峰/漏报，got %d/%d", idle.ShaveTriggers, idle.ForecastMiss)
	}

	// q0.9 覆盖率硬线：实测 86%，低于此说明 fixture 或对齐口径坏了
	if got := 100 * float64(covered) / float64(present); got < 85 {
		t.Errorf("q0.9 覆盖率 %.1f%% 低于实测基线 86%%", got)
	}
}

// findAlgo 取出指定算法的回测结果。
func findAlgo(t *testing.T, points []SBacktestPoint, cfg SBacktestConfig, name string) SBacktestResult {
	t.Helper()
	for _, r := range BacktestAlgorithms(points, cfg) {
		if r.Algorithm == name {
			return r
		}
	}
	t.Fatalf("未找到算法 %s", name)
	return SBacktestResult{}
}
