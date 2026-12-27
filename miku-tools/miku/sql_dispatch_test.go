package miku

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"mikutool/config"
)

func TestDispatchBucketMatcher(t *testing.T) {
	for _, tc := range []struct{ app, op, want string }{
		{"", "=", ""},
		{" nuoyun , other", "=", `bucketid="nuoyun"`},
		{"nuoyun", "!=", `bucketid!="nuoyun"`},
		{"a.b,c|d", "in", `bucketid=~"a\\.b|c\\|d"`},
		{"a+b", "not in", `bucketid!~"a\\+b"`},
		{"a\"b", "=", `bucketid="a\"b"`},
	} {
		got, err := dispatchBucketMatcher(tc.app, tc.op)
		if err != nil || got != tc.want {
			t.Fatalf("matcher(%q, %q) = %q, %v; want %q", tc.app, tc.op, got, err, tc.want)
		}
	}
	if _, err := dispatchBucketMatcher("nuoyun", "like"); err == nil {
		t.Fatal("invalid operator was accepted")
	}
}

func TestDispatchMetricWindows(t *testing.T) {
	day, _ := time.ParseInLocation("20060102", "20261227", dispatchLocation)
	for _, granularity := range []int{1, 5, 7, 60, 90, 1440} {
		r := dispatchCountsRequest{Day: "20261227", HourStart: 1, HourEnd: 2, Granularity: granularity}
		queries := dispatchMetricQueries(r, day, `bucketid="nuoyun"`)
		for _, dimension := range []string{"node", "user"} {
			cursor := day.Unix() + 3600
			for _, q := range queries {
				if q.Dimension != dimension {
					continue
				}
				metric := "miku_sched_sched_dispatch_total"
				if dimension == "user" {
					metric = "miku_sched_sched_user_dispatch_total"
				}
				if !strings.Contains(q.Query, metric) || !strings.Contains(q.Query, fmt.Sprintf("[%ds]", q.Step)) {
					t.Fatalf("wrong metric/window: %+v", q)
				}
				for ts := q.Start; ts <= q.End; ts += q.Step {
					if ts-q.Step != cursor {
						t.Fatalf("granularity=%d: gap/overlap at %d; cursor=%d", granularity, ts, cursor)
					}
					cursor = ts
				}
			}
			if cursor != day.Unix()+3*3600 {
				t.Fatalf("granularity=%d: window ended at %d", granularity, cursor)
			}
		}
	}
}

func TestDispatchCountsHandler(t *testing.T) {
	day, _ := time.ParseInLocation("20060102", "20261227", dispatchLocation)
	requests := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		q := r.URL.Query()
		if r.URL.Path != "/api/v1/query_range" || q.Get("start") != fmt.Sprint(day.Unix()+300) || q.Get("end") != fmt.Sprint(day.Unix()+3600) || q.Get("step") != "300" {
			t.Errorf("unexpected range: %s", r.URL)
		}
		labels := map[string]string{"nodeid": "node-a"}
		if strings.Contains(q.Get("query"), "sched_user_dispatch_total") {
			labels = map[string]string{"user_region": "江苏", "user_isp": "移动"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{
			"resultType": "matrix", "result": []any{map[string]any{"metric": labels, "values": []any{[]any{day.Unix() + 300, "10.5"}}}},
		}})
	}))
	defer upstream.Close()
	s := NewSQLServer(&config.Config{SQLPrometheusURL: upstream.URL})
	w := httptest.NewRecorder()
	s.dispatchCountsHandler(w, httptest.NewRequest(http.MethodPost, "/api/v1/dispatch/counts", strings.NewReader(`{"day":"20261227","hour_start":0,"hour_end":0,"granularity":5,"app":"nuoyun","app_op":"="}`)))
	var result struct {
		Node  dispatchMetricRows `json:"node"`
		User  dispatchMetricRows `json:"user"`
		Error string             `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Error != "" {
		t.Fatalf("invalid response: %s; %v", w.Body.String(), err)
	}
	if requests != 2 || !reflect.DeepEqual(result.Node.Rows, [][]any{{"node-a", "2026-12-27 00:00", "", "", 10.5}}) || !reflect.DeepEqual(result.User.Rows, [][]any{{"", "2026-12-27 00:00", "移动", "江苏", 10.5}}) {
		t.Fatalf("wrong projections or bucket start: %s", w.Body.String())
	}
}

func TestDispatchMetricRejectsInvalidResults(t *testing.T) {
	day, _ := time.ParseInLocation("20060102", "20261227", dispatchLocation)
	q := dispatchMetricQuery{Start: day.Unix() + 300, End: day.Unix() + 300, Step: 300}
	for _, body := range []string{
		`{"status":"error","error":"unavailable"}`,
		`{"status":"success","isPartial":true,"data":{"resultType":"matrix","result":[]}}`,
		`{"status":"success","warnings":["incomplete"],"data":{"resultType":"matrix","result":[]}}`,
		`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[1798301100,"NaN"]]}]}}`,
		`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[1798301100,"-1"]]}]}}`,
		`{"status":"success","data":{"resultType":"matrix","result":[{"values":[[]]}]}}`,
		`<html>login required</html>`,
	} {
		t.Run(body, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
			defer upstream.Close()
			if rows, err := queryDispatchMetric(context.Background(), upstream.URL, q, day, 5); err == nil {
				t.Fatalf("invalid result became counts: %v", rows)
			}
		})
	}
}

func TestDispatchPartialWindowLabel(t *testing.T) {
	day, _ := time.ParseInLocation("20060102", "20261227", dispatchLocation)
	// The selected hour starts at 01:00, inside the 00:56-01:03 bucket.
	end := day.Unix() + 63*60
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"nodeid":"a"},"values":[[%d,"9"]]}]}}`, end)
	}))
	defer upstream.Close()
	rows, err := queryDispatchMetric(context.Background(), upstream.URL, dispatchMetricQuery{Start: end, End: end, Step: 180}, day, 7)
	if err != nil || len(rows) != 1 || rows[0][1] != "2026-12-27 00:56" {
		t.Fatalf("partial bucket label: rows=%v, error=%v", rows, err)
	}
}

func TestDispatchRequestValidation(t *testing.T) {
	for _, body := range []string{
		`{"day":"20260230","granularity":5}`,
		`{"day":"20261227","hour_start":2,"hour_end":1,"granularity":5}`,
		`{"day":"20261227","hour_end":24,"granularity":5}`,
		`{"day":"20261227","granularity":0}`,
		`{"day":"20261227","granularity":1.5}`,
	} {
		w := httptest.NewRecorder()
		NewSQLServer(nil).dispatchCountsHandler(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if !strings.Contains(w.Body.String(), `"error"`) {
			t.Fatalf("invalid request accepted: %s", body)
		}
	}
}
