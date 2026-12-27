package miku

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "embed"
	"mikutool/config"
	"mikutool/public/util"
)

//go:embed sql/html/index.html
var sqlPageHTML string

const (
	defaultSQLCatalog = "hive_miku"
	defaultSQLSchema  = "miku"
	defaultSQLPort    = 8081
	sqlQueryTimeout   = 3 * time.Minute
)

// trinoHost 返回集群对应的 trino 网关；YZH 集群有 kodofs2(ods_app_miku_streamd) 表
type trinoCluster struct {
	Name    string `json:"name"`
	Host    string `json:"host"`
	Catalog string `json:"catalog"`
	Schema  string `json:"schema"`
}

var trinoClusters = []trinoCluster{
	{Name: "jf", Host: util.TrinoHost, Catalog: defaultSQLCatalog, Schema: defaultSQLSchema},
	{Name: "yzh", Host: util.TrinoHostYZH, Catalog: "hive", Schema: "kodofs2"},
}

// resolveCluster 按名称找到集群配置，未知名称回落到 jf
func resolveCluster(name string) trinoCluster {
	for _, c := range trinoClusters {
		if strings.EqualFold(c.Name, name) {
			return c
		}
	}
	return trinoClusters[0]
}

// SQLServer SQL 查询页面 (前端构造 SQL，后端执行 trino 查询)
type SQLServer struct {
	config *config.Config
	port   int

	mu      sync.Mutex
	running map[string]context.CancelFunc // requestId -> cancel
}

func NewSQLServer(cfg *config.Config) *SQLServer {
	port := defaultSQLPort
	if cfg != nil && cfg.Port > 0 {
		port = cfg.Port
	}
	return &SQLServer{config: cfg, port: port, running: make(map[string]context.CancelFunc)}
}

// register 登记一个运行中的查询，便于外部强制取消
func (s *SQLServer) register(id string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running[id] = cancel
}

func (s *SQLServer) unregister(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, id)
}

// cancelQuery 取消指定查询，返回是否找到了对应的运行中查询
func (s *SQLServer) cancelQuery(id string) bool {
	s.mu.Lock()
	cancel, ok := s.running[id]
	s.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

// cancelAll 取消全部运行中的查询
func (s *SQLServer) cancelAll() int {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.running))
	for _, c := range s.running {
		cancels = append(cancels, c)
	}
	s.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	return len(cancels)
}

func (s *SQLServer) StartServer() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.homeHandler)
	mux.HandleFunc("/api/v1/catalogs", s.catalogsHandler)
	mux.HandleFunc("/api/v1/schemas", s.schemasHandler)
	mux.HandleFunc("/api/v1/tables", s.tablesHandler)
	mux.HandleFunc("/api/v1/columns", s.columnsHandler)
	mux.HandleFunc("/api/v1/query", s.queryHandler)
	mux.HandleFunc("/api/v1/query/cancel", s.cancelQueryHandler)
	mux.HandleFunc("/api/v1/dispatch/debug", s.dispatchDebugHandler)
	mux.HandleFunc("/api/v1/dispatch/counts", s.dispatchCountsHandler)
	mux.HandleFunc("/api/v1/presets", s.presetsHandler)
	mux.HandleFunc("/api/v1/presets/", s.presetsHandler)

	fmt.Println("SQL 查询页面启动成功！")
	fmt.Printf("请访问: http://localhost:%d\n", s.port)
	log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", s.port), mux))
}

func (s *SQLServer) dispatchDebugHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RawDispatch  [][]string `json:"raw_dispatch"`
		RawConnected [][]string `json:"raw_connected"`
		ByNode       [][]string `json:"by_node"`
		ByRegionISP  [][]string `json:"by_region_isp"`
		Overall      [][]string `json:"overall"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20))
	if err := decoder.Decode(&req); err != nil {
		writeJSONError(w, fmt.Errorf("解析调度 Debug 数据失败: %w", err))
		return
	}
	files := map[string][][]string{
		"raw_dispatch.csv": req.RawDispatch, "raw_connected.csv": req.RawConnected,
		"by_node.csv": req.ByNode, "by_region_isp.csv": req.ByRegionISP, "overall.csv": req.Overall,
	}
	for name, records := range files {
		if len(records) == 0 {
			writeJSONError(w, fmt.Errorf("缺少 %s 的 CSV 表头", name))
			return
		}
	}
	const root = "/tmp/mikutool"
	if err := os.MkdirAll(root, 0700); err != nil {
		writeJSONError(w, err)
		return
	}
	dir, err := os.MkdirTemp(root, "dispatch-"+time.Now().Format("20060102-150405")+"-")
	if err != nil {
		writeJSONError(w, err)
		return
	}
	for name, records := range files {
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			err = csv.NewWriter(file).WriteAll(records)
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			writeJSONError(w, fmt.Errorf("保存 %s 失败: %w", name, err))
			return
		}
	}
	writeJSON(w, map[string]string{"dir": dir})
}

func (s *SQLServer) homeHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// 页面 HTML 内嵌在二进制里，禁止缓存，保证替换二进制后刷新即可看到最新界面
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(sqlPageHTML))
}

// catalogsHandler 返回 trino 中所有 catalog(database)
func (s *SQLServer) catalogsHandler(w http.ResponseWriter, r *http.Request) {
	cl := resolveCluster(queryParam(r, "cluster", ""))
	rs, err := util.TrinoQueryRowsHostCtx(r.Context(), cl.Host, "", "", "SHOW CATALOGS")
	if err != nil {
		writeJSONError(w, err)
		return
	}
	names := rs.FirstColumn()
	if len(names) == 0 {
		names = []string{cl.Catalog}
	}
	writeJSON(w, map[string]any{
		"catalogs": names,
		"default":  cl.Catalog,
		"clusters": trinoClusters,
		"cluster":  cl.Name,
	})
}

// schemasHandler 返回指定 catalog 下的 schema
func (s *SQLServer) schemasHandler(w http.ResponseWriter, r *http.Request) {
	cl := resolveCluster(queryParam(r, "cluster", ""))
	catalog := queryParam(r, "catalog", cl.Catalog)
	sql := fmt.Sprintf("SHOW SCHEMAS FROM %s", quoteIdent(catalog))
	rs, err := util.TrinoQueryRowsHostCtx(r.Context(), cl.Host, "", "", sql)
	if err != nil {
		writeJSONError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"schemas": rs.FirstColumn(),
		"default": cl.Schema,
	})
}

// tablesHandler 列出 schema 下的所有表
// 用 SHOW TABLES 而不是 information_schema：YZH 集群的网关会拦截不含 day/ts
// 分区字段的 information_schema 查询（报「Query killed」），SHOW 语句不受限。
func (s *SQLServer) tablesHandler(w http.ResponseWriter, r *http.Request) {
	cl := resolveCluster(queryParam(r, "cluster", ""))
	catalog := queryParam(r, "catalog", cl.Catalog)
	schema := queryParam(r, "schema", cl.Schema)
	sql := fmt.Sprintf("SHOW TABLES FROM %s.%s", quoteIdent(catalog), quoteIdent(schema))
	rs, err := util.TrinoQueryRowsHostCtx(r.Context(), cl.Host, "", "", sql)
	if err != nil {
		writeJSONError(w, err)
		return
	}
	tables := rs.FirstColumn()
	sort.Strings(tables)
	writeJSON(w, map[string]any{"tables": tables})
}

// columnsHandler 返回表的全部字段名(供前端复选框展示)
// 同样使用 SHOW COLUMNS，兼容 YZH 网关的分区字段拦截。
func (s *SQLServer) columnsHandler(w http.ResponseWriter, r *http.Request) {
	cl := resolveCluster(queryParam(r, "cluster", ""))
	catalog := queryParam(r, "catalog", cl.Catalog)
	schema := queryParam(r, "schema", cl.Schema)
	table := queryParam(r, "table", "")
	if table == "" {
		writeJSON(w, map[string]any{"columns": []any{}})
		return
	}
	sql := fmt.Sprintf("SHOW COLUMNS FROM %s.%s.%s",
		quoteIdent(catalog), quoteIdent(schema), quoteIdent(table))
	rs, err := util.TrinoQueryRowsHostCtx(r.Context(), cl.Host, "", "", sql)
	if err != nil {
		writeJSONError(w, err)
		return
	}
	columns := make([]map[string]string, 0, len(rs.Rows))
	for _, row := range rs.Rows {
		if len(row) < 2 {
			continue
		}
		columns = append(columns, map[string]string{
			"name": fmt.Sprint(row[0]),
			"type": fmt.Sprint(row[1]),
		})
	}
	writeJSON(w, map[string]any{"columns": columns})
}

type sqlQueryRequest struct {
	Cluster   string `json:"cluster"`
	Catalog   string `json:"catalog"`
	Schema    string `json:"schema"`
	SQL       string `json:"sql"`
	RequestID string `json:"request_id"`
}

// queryHandler 执行前端构造的 SQL
func (s *SQLServer) queryHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req sqlQueryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, fmt.Errorf("请求解析失败: %v", err))
		return
	}
	req.SQL = strings.TrimSpace(req.SQL)
	if req.SQL == "" {
		writeJSONError(w, fmt.Errorf("SQL 不能为空"))
		return
	}
	if req.Catalog == "" {
		req.Catalog = defaultSQLCatalog
	}
	if req.RequestID == "" {
		req.RequestID = fmt.Sprintf("q_%d", time.Now().UnixNano())
	}
	cl := resolveCluster(req.Cluster)

	ctx, cancel := context.WithTimeout(r.Context(), sqlQueryTimeout)
	s.register(req.RequestID, cancel)
	defer func() {
		s.unregister(req.RequestID)
		cancel()
	}()

	start := time.Now()
	rs, err := util.TrinoQueryRowsHostCtx(ctx, cl.Host, req.Catalog, req.Schema, req.SQL)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		if ctx.Err() == context.Canceled || util.IsQueryCancelled(err) {
			log.Printf("sql query cancelled, requestId=%s elapsed=%dms sql=%s", req.RequestID, elapsed, req.SQL)
			writeJSON(w, map[string]any{
				"error":      "查询已取消",
				"cancelled":  true,
				"request_id": req.RequestID,
				"elapsed_ms": elapsed,
			})
			return
		}
		log.Printf("sql query failed, catalog=%s schema=%s err=%v sql=%s", req.Catalog, req.Schema, err, req.SQL)
		writeJSONError(w, err)
		return
	}
	log.Printf("sql query done, rows=%d elapsed=%dms sql=%s", len(rs.Rows), elapsed, req.SQL)

	writeJSON(w, map[string]any{
		"columns":    rs.Columns,
		"rows":       rs.Rows,
		"row_count":  len(rs.Rows),
		"elapsed_ms": elapsed,
		"sql":        req.SQL,
		"request_id": req.RequestID,
	})
}

// cancelQueryHandler 强制停止正在执行的查询
// POST /api/v1/query/cancel  {"request_id":"..."}；request_id 为空时取消全部运行中的查询
func (s *SQLServer) cancelQueryHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RequestID string `json:"request_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	req.RequestID = strings.TrimSpace(req.RequestID)

	if req.RequestID == "" {
		n := s.cancelAll()
		log.Printf("sql cancel all: %d running queries", n)
		writeJSON(w, map[string]any{"cancelled": n > 0, "count": n})
		return
	}
	ok := s.cancelQuery(req.RequestID)
	count := 0
	if ok {
		count = 1
	}
	log.Printf("sql cancel requestId=%s found=%v", req.RequestID, ok)
	writeJSON(w, map[string]any{"cancelled": ok, "count": count, "request_id": req.RequestID})
}

/* ---------------- 用户自定义预设（保存在本地文件） ---------------- */

// sqlPresetCond 单条筛选条件：field 为表字段或 remote-isp/remote-region 等别名，
// op 取值：=、!=、in、not in、like（包含）、not like、range（>=value 且 <=value2）。
type sqlPresetCond struct {
	Field  string `json:"field"`
	Op     string `json:"op"`
	Value  string `json:"value"`
	Value2 string `json:"value2,omitempty"` // 仅 range 使用
}

// sqlPresetAgg 预设里的聚合统计（分组字段等）
type sqlPresetAgg struct {
	On      bool   `json:"on,omitempty"`
	Minute  bool   `json:"minute,omitempty"`
	Group   string `json:"group,omitempty"`
	Func    string `json:"func,omitempty"`
	Field   string `json:"field,omitempty"`
	Alias   string `json:"alias,omitempty"`
	Percent bool   `json:"percent,omitempty"`
}

// sqlPreset 用户自定义预设
type sqlPreset struct {
	Name       string          `json:"name"`
	Desc       string          `json:"desc,omitempty"`
	Conditions []sqlPresetCond `json:"conditions"`
	OrderBy    string          `json:"order_by,omitempty"`
	OrderDir   string          `json:"order_dir,omitempty"`
	Agg        *sqlPresetAgg   `json:"agg,omitempty"`
	Pinned     []string        `json:"pinned,omitempty"`   // 优先展示字段
	Excluded   []string        `json:"excluded,omitempty"` // 排除字段
	// CountStarGroup 勾选 count(*) 后的分组方式：none=总行数，checked=按勾选字段分组
	CountStarGroup string `json:"count_star_group,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

type sqlPresetFile struct {
	Presets []sqlPreset `json:"presets"`
}

// presetDir 返回用户自定义预设目录：mikutool.yaml 的 sql_preset_dir，默认 ~/.mikutools
func (s *SQLServer) presetDir() string {
	if s.config != nil {
		if d := strings.TrimSpace(s.config.SQLPresetDir); d != "" {
			return expandHome(d)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mikutools"
	}
	return filepath.Join(home, ".mikutools")
}

func (s *SQLServer) presetFile() string {
	return filepath.Join(s.presetDir(), "sql_presets.json")
}

func (s *SQLServer) loadPresets() ([]sqlPreset, error) {
	data, err := os.ReadFile(s.presetFile())
	if err != nil {
		if os.IsNotExist(err) {
			return []sqlPreset{}, nil
		}
		return nil, err
	}
	var f sqlPresetFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("解析预设文件失败(%s): %v", s.presetFile(), err)
	}
	return f.Presets, nil
}

func (s *SQLServer) savePresets(list []sqlPreset) error {
	dir := s.presetDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建预设目录失败(%s): %v", dir, err)
	}
	data, err := json.MarshalIndent(sqlPresetFile{Presets: list}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := s.presetFile() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("写入预设文件失败: %v", err)
	}
	return os.Rename(tmp, s.presetFile())
}

// presetsHandler 预设读写接口
// GET  /api/v1/presets                 列出全部预设
// POST /api/v1/presets                 新增或保存（body: {name, desc, conditions, old_name}）
// POST /api/v1/presets/delete          删除（body: {name}）
func (s *SQLServer) presetsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		list, err := s.loadPresets()
		if err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, map[string]any{"presets": list, "dir": s.presetDir()})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	action := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/presets"), "/")
	if action == "/delete" {
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, fmt.Errorf("请求解析失败: %v", err))
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			writeJSONError(w, fmt.Errorf("预设名称不能为空"))
			return
		}
		list, err := s.loadPresets()
		if err != nil {
			writeJSONError(w, err)
			return
		}
		out := make([]sqlPreset, 0, len(list))
		found := false
		for _, p := range list {
			if p.Name == name {
				found = true
				continue
			}
			out = append(out, p)
		}
		if !found {
			writeJSONError(w, fmt.Errorf("预设不存在: %s", name))
			return
		}
		if err := s.savePresets(out); err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, map[string]any{"deleted": true, "presets": out, "dir": s.presetDir()})
		return
	}

	// 放宽解析：value / value2 可能被前端以数字、布尔传递，统一按字符串处理
	var raw struct {
		Name     string        `json:"name"`
		Desc     string        `json:"desc"`
		OldName  string        `json:"old_name"`
		OrderBy  string        `json:"order_by"`
		OrderDir string        `json:"order_dir"`
		Agg      *sqlPresetAgg `json:"agg"`
		Pinned   []string      `json:"pinned"`
		Excluded []string      `json:"excluded"`
		// CountStarGroup 见 sqlPreset
		CountStarGroup string `json:"count_star_group"`
		Conditions     []struct {
			Field  string `json:"field"`
			Op     string `json:"op"`
			Value  any    `json:"value"`
			Value2 any    `json:"value2"`
		} `json:"conditions"`
	}
	if err := json.NewDecoder(bytes.NewReader(mustReadAll(r))).Decode(&raw); err != nil {
		writeJSONError(w, fmt.Errorf("请求解析失败: %v", err))
		return
	}
	req := struct {
		Name     string
		Desc     string
		OldName  string
		OrderBy  string
		OrderDir string
		Agg      *sqlPresetAgg
		Pinned   []string
		Excluded []string
		// CountStarGroup 见 sqlPreset
		CountStarGroup string
		Conditions     []sqlPresetCond
	}{
		Name:           raw.Name,
		Desc:           raw.Desc,
		OldName:        raw.OldName,
		OrderBy:        strings.TrimSpace(raw.OrderBy),
		OrderDir:       strings.TrimSpace(raw.OrderDir),
		Agg:            raw.Agg,
		Pinned:         trimNonEmpty(raw.Pinned),
		Excluded:       trimNonEmpty(raw.Excluded),
		CountStarGroup: strings.TrimSpace(raw.CountStarGroup),
	}
	for _, c := range raw.Conditions {
		req.Conditions = append(req.Conditions, sqlPresetCond{
			Field:  strings.TrimSpace(c.Field),
			Op:     strings.TrimSpace(c.Op),
			Value:  stringifyValue(c.Value),
			Value2: stringifyValue(c.Value2),
		})
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeJSONError(w, fmt.Errorf("预设名称不能为空"))
		return
	}
	conds := make([]sqlPresetCond, 0, len(req.Conditions))
	for _, c := range req.Conditions {
		if c.Field == "" {
			continue
		}
		if c.Op == "" {
			c.Op = "="
		}
		conds = append(conds, c)
	}
	if req.Agg != nil {
		req.Agg.Group = strings.TrimSpace(req.Agg.Group)
		req.Agg.Func = strings.TrimSpace(req.Agg.Func)
		req.Agg.Field = strings.TrimSpace(req.Agg.Field)
		req.Agg.Alias = strings.TrimSpace(req.Agg.Alias)
	}
	// count(*) 分组方式只接受 none / checked
	if req.CountStarGroup != "checked" {
		req.CountStarGroup = ""
	}
	hasExtras := req.OrderBy != "" || req.Agg != nil || len(req.Pinned) > 0 ||
		len(req.Excluded) > 0 || req.CountStarGroup != ""
	if len(conds) == 0 && !hasExtras {
		writeJSONError(w, fmt.Errorf("至少配置一条筛选条件，或保存排序/分组/优先/排除字段"))
		return
	}

	preset := sqlPreset{
		Name:           name,
		Desc:           strings.TrimSpace(req.Desc),
		Conditions:     conds,
		OrderBy:        req.OrderBy,
		OrderDir:       req.OrderDir,
		Agg:            req.Agg,
		Pinned:         req.Pinned,
		Excluded:       req.Excluded,
		CountStarGroup: req.CountStarGroup,
		UpdatedAt:      time.Now().Format(time.RFC3339),
	}

	list, err := s.loadPresets()
	if err != nil {
		writeJSONError(w, err)
		return
	}
	oldName := strings.TrimSpace(req.OldName)
	idx := -1
	if oldName != "" {
		for i, p := range list {
			if p.Name == oldName {
				idx = i
				break
			}
		}
		if idx < 0 {
			writeJSONError(w, fmt.Errorf("要修改的预设不存在: %s", oldName))
			return
		}
		// 改名后不能与其它已有预设重名
		for _, p := range list {
			if p.Name == name && p.Name != oldName {
				writeJSONError(w, fmt.Errorf("预设名称已存在: %s", name))
				return
			}
		}
	} else {
		for _, p := range list {
			if p.Name == name {
				writeJSONError(w, fmt.Errorf("预设名称已存在: %s", name))
				return
			}
		}
	}
	if idx >= 0 {
		list[idx] = preset
	} else {
		list = append(list, preset)
	}
	if err := s.savePresets(list); err != nil {
		writeJSONError(w, err)
		return
	}
	writeJSON(w, map[string]any{"saved": true, "presets": list, "dir": s.presetDir()})
}

func mustReadAll(r *http.Request) []byte {
	defer r.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(r.Body)
	return buf.Bytes()
}

// stringifyValue 把 JSON 值统一转成字符串（数字/布尔也能直接当筛选值用）
func stringifyValue(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", t))
	}
}

func trimNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := map[string]struct{}{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		key := strings.ToLower(s)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, err error) {
	writeJSON(w, map[string]any{"error": err.Error()})
}

func queryParam(r *http.Request, key, def string) string {
	v := strings.TrimSpace(r.URL.Query().Get(key))
	if v == "" {
		return def
	}
	return v
}

// quoteIdent 双引号包裹标识符，避免特殊字符或关键字冲突
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// SQL 启动 SQL 查询页面
func SQL(cfg *config.Config) {
	NewSQLServer(cfg).StartServer()
}
