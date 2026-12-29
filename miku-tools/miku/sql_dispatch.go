package miku

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MIKU-诺云 (nRgq2f6vk), datasource 303_pili_vm, panels 65-69.
const dispatchPrometheusURL = "https://vm-select.mvm.qiniu.io/select/303/prometheus"

var dispatchLocation = time.FixedZone("Asia/Shanghai", 8*60*60)

type dispatchCountsRequest struct {
	Day         string `json:"day"`
	HourStart   int    `json:"hour_start"`
	HourEnd     int    `json:"hour_end"`
	Granularity int    `json:"granularity"`
	App         string `json:"app"`
	AppOp       string `json:"app_op"`
}

func (r dispatchCountsRequest) validate() (time.Time, error) {
	day, err := time.ParseInLocation("20060102", r.Day, dispatchLocation)
	if err != nil || len(r.Day) != 8 {
		return time.Time{}, fmt.Errorf("调度查询 day 必须为 YYYYMMDD")
	}
	if r.HourStart < 0 || r.HourEnd > 23 || r.HourStart > r.HourEnd || r.Granularity < 1 || r.Granularity > 1440 {
		return time.Time{}, fmt.Errorf("调度查询需要有效的 hour 范围和 1-1440 分钟的时间粒度")
	}
	return day, nil
}

// bucketid and SQL appname must select exactly the same buckets. Quote each
// value before constructing the regexp so bucket names cannot inject PromQL.
func dispatchBucketMatcher(app, op string) (string, error) {
	var values []string
	for _, v := range strings.Split(app, ",") {
		if v = strings.TrimSpace(v); v != "" {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return "", nil
	}
	switch op {
	case "", "=", "!=":
		if op == "" {
			op = "="
		}
		return "bucketid" + op + strconv.Quote(values[0]), nil
	case "in", "not in":
		for i := range values {
			values[i] = regexp.QuoteMeta(values[i])
		}
		matcher := "=~"
		if op == "not in" {
			matcher = "!~"
		}
		return "bucketid" + matcher + strconv.Quote(strings.Join(values, "|")), nil
	default:
		return "", fmt.Errorf("不支持的 bucket 运算符: %s", op)
	}
}

type dispatchMetricRows struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
}

type dispatchMetricQuery struct {
	Dimension string `json:"dimension"`
	Query     string `json:"query"`
	Start     int64  `json:"start"`
	End       int64  `json:"end"`
	Step      int64  `json:"step"`
}

// Query full, non-overlapping windows at their END, then label each sample by
// its bucket START, just like the SQL GROUP BY. Clip boundary windows to the
// selected hours; this also supports 7-minute and >60-minute granularities.
func dispatchMetricQueries(r dispatchCountsRequest, day time.Time, matcher string) []dispatchMetricQuery {
	step := int64(r.Granularity * 60)
	start := day.Unix() + int64(r.HourStart)*3600
	end := day.Unix() + int64(r.HourEnd+1)*3600
	var windows []dispatchMetricQuery
	for cursor := start; cursor < end; {
		next := min(end, day.Unix()+((cursor-day.Unix())/step+1)*step)
		duration := next - cursor
		if len(windows) > 0 && windows[len(windows)-1].Step == duration {
			windows[len(windows)-1].End = next
		} else {
			windows = append(windows, dispatchMetricQuery{Start: next, End: next, Step: duration})
		}
		cursor = next
	}
	var queries []dispatchMetricQuery
	for _, dimension := range []string{"node", "user"} {
		metric, labels := "miku_sched_sched_dispatch_total", "nodeid"
		if dimension == "user" {
			metric, labels = "miku_sched_sched_user_dispatch_total", "user_region,user_isp"
		}
		for _, window := range windows {
			window.Dimension = dimension
			window.Query = fmt.Sprintf("sum by (%s) (increase(%s{%s}[%ds]))", labels, metric, matcher, window.Step)
			queries = append(queries, window)
		}
	}
	return queries
}

func queryDispatchMetric(ctx context.Context, baseURL string, query dispatchMetricQuery, day time.Time, granularity int) ([][]any, error) {
	params := url.Values{
		"query": {query.Query}, "start": {strconv.FormatInt(query.Start, 10)},
		"end": {strconv.FormatInt(query.End, 10)}, "step": {strconv.FormatInt(query.Step, 10)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v1/query_range?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取调度指标失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("调度指标接口返回 HTTP %d", resp.StatusCode)
	}
	var result struct {
		Status    string   `json:"status"`
		Error     string   `json:"error"`
		IsPartial bool     `json:"isPartial"`
		Warnings  []string `json:"warnings"`
		Data      struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string   `json:"metric"`
				Values [][]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("解析调度指标失败: %w", err)
	}
	if result.Status != "success" || result.IsPartial || len(result.Warnings) > 0 || result.Data.ResultType != "matrix" {
		return nil, fmt.Errorf("调度指标查询失败或数据不完整: %s %s", result.Error, strings.Join(result.Warnings, "; "))
	}
	rows := make([][]any, 0)
	for _, series := range result.Data.Result {
		for _, sample := range series.Values {
			var ts float64
			var raw string
			if len(sample) != 2 || json.Unmarshal(sample[0], &ts) != nil || json.Unmarshal(sample[1], &raw) != nil {
				return nil, fmt.Errorf("调度指标样本格式错误")
			}
			count, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(count) || math.IsInf(count, 0) || count < 0 {
				return nil, fmt.Errorf("调度指标计数无效: %s", raw)
			}
			seconds := int64(granularity * 60)
			bucket := day.Unix() + (int64(ts)-query.Step-day.Unix())/seconds*seconds
			rows = append(rows, []any{series.Metric["nodeid"], time.Unix(bucket, 0).In(dispatchLocation).Format("2006-01-02 15:04"), series.Metric["user_isp"], series.Metric["user_region"], count})
		}
	}
	return rows, nil
}

func (s *SQLServer) dispatchCountsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req dispatchCountsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, fmt.Errorf("解析调度查询失败: %w", err))
		return
	}
	day, err := req.validate()
	if err != nil {
		writeJSONError(w, err)
		return
	}
	matcher, err := dispatchBucketMatcher(req.App, req.AppOp)
	if err != nil {
		writeJSONError(w, err)
		return
	}
	baseURL := dispatchPrometheusURL
	if s.config != nil && strings.TrimSpace(s.config.SQLPrometheusURL) != "" {
		baseURL = strings.TrimSpace(s.config.SQLPrometheusURL)
	}
	ctx, cancel := context.WithTimeout(r.Context(), sqlQueryTimeout)
	defer cancel()
	queries := dispatchMetricQueries(req, day, matcher)
	columns := []string{"nodeid", "time", "remote-isp", "remote-region", "count"}
	groups := map[string]*dispatchMetricRows{
		"node": {Columns: columns, Rows: [][]any{}},
		"user": {Columns: columns, Rows: [][]any{}},
	}
	for _, query := range queries {
		rows, err := queryDispatchMetric(ctx, baseURL, query, day, req.Granularity)
		if err != nil {
			writeJSONError(w, err)
			return
		}
		groups[query.Dimension].Rows = append(groups[query.Dimension].Rows, rows...)
	}
	writeJSON(w, map[string]any{"node": groups["node"], "user": groups["user"], "queries": queries, "source": baseURL})
}
