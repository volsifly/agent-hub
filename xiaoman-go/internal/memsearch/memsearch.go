// Package memsearch 提供小满轻量级 L1+L2 混合记忆检索引擎：
//   - L1：SQLite FTS5 + 中文 Bigram 分词 + BM25 排序（零外部依赖，毫秒级）
//   - L2：OpenAI 兼容 /v1/embeddings 向量持久化 + 纯 Go 内存余弦相似度 + RRF 融合排序
//
// 索引范围：memory.md、AGENTS.md、notebook/*.md、notebook/archive/*.md、skills/**/*.md。
// 当未配置 EMBEDDING_API_KEY / EMBEDDING_BASE_URL 时自动优雅降级为纯 L1 检索。
package memsearch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// EmbedConfig 向量模型配置（兼容 OpenAI / Ollama / 硅基流动 / 智谱等 /v1/embeddings）。
type EmbedConfig struct {
	BaseURL string
	APIKey  string
	Model   string
}

// Enabled 判断是否配置了可用的 Embedding 服务。
func (c EmbedConfig) Enabled() bool {
	return strings.TrimSpace(c.BaseURL) != "" && strings.TrimSpace(c.Model) != ""
}

// Hit 单条召回结果（渐进披露：只返回摘要片段，按需再读原文）。
type Hit struct {
	Path    string  `json:"path"`
	Scope   string  `json:"scope"` // memory | notebook | archive | skill
	Title   string  `json:"title"`
	Snippet string  `json:"snippet"`
	Score   float64 `json:"score"`
	Source  string  `json:"source"` // hybrid | fts | vector
	ModTime string  `json:"mod_time"`
}

type memVec struct {
	Path    string
	Scope   string
	Title   string
	Content string
	ModTime string
	Vec     []float32
	Norm    float64
}

// Engine 混合记忆检索引擎。
type Engine struct {
	db      *sql.DB
	dataDir string
	embed   EmbedConfig
	client  *http.Client

	mu       sync.RWMutex
	vecs     map[string]memVec
	lastSync time.Time
}

// New 创建并初始化记忆检索引擎（复用现有 SQLite 连接）。
func New(sqlDB *sql.DB, dataDir string, embed EmbedConfig) (*Engine, error) {
	if embed.BaseURL == "" {
		embed.BaseURL = strings.TrimSpace(os.Getenv("EMBEDDING_BASE_URL"))
	}
	if embed.APIKey == "" {
		embed.APIKey = strings.TrimSpace(os.Getenv("EMBEDDING_API_KEY"))
	}
	if embed.Model == "" {
		embed.Model = strings.TrimSpace(os.Getenv("EMBEDDING_MODEL"))
		if embed.Model == "" {
			embed.Model = "text-embedding-3-small"
		}
	}
	e := &Engine{
		db:      sqlDB,
		dataDir: dataDir,
		embed:   embed,
		client:  &http.Client{Timeout: 15 * time.Second},
		vecs:    make(map[string]memVec),
	}
	if err := e.initSchema(); err != nil {
		return nil, err
	}
	_ = e.loadVectorsFromDB()
	return e, nil
}

func (e *Engine) initSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS memory_docs (
			path TEXT PRIMARY KEY,
			scope TEXT NOT NULL,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			content_hash TEXT NOT NULL,
			mod_time TEXT NOT NULL,
			embedding BLOB
		);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS memory_docs_fts USING fts5(
			path UNINDEXED,
			scope UNINDEXED,
			title,
			tokens,
			tokenize='unicode61'
		);`,
	}
	for _, s := range stmts {
		if _, err := e.db.Exec(s); err != nil {
			return fmt.Errorf("memsearch init schema: %w", err)
		}
	}
	return nil
}

// TokenizeText 对中英文混合文本做分词：保留英文/数字词，对连续中文字符生成 Bigram，
// 让 SQLite FTS5 在无外部中文分词插件的情况下依然具备高精度中文召回能力。
func TokenizeText(s string) string {
	var out []string
	var asciiBuf strings.Builder
	var cjkRunes []rune

	flushASCII := func() {
		if asciiBuf.Len() > 0 {
			out = append(out, strings.ToLower(asciiBuf.String()))
			asciiBuf.Reset()
		}
	}
	flushCJK := func() {
		if len(cjkRunes) == 0 {
			return
		}
		if len(cjkRunes) == 1 {
			out = append(out, string(cjkRunes[0]))
		} else {
			for i := 0; i < len(cjkRunes)-1; i++ {
				out = append(out, string(cjkRunes[i:i+2]))
			}
		}
		cjkRunes = cjkRunes[:0]
	}

	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			flushASCII()
			cjkRunes = append(cjkRunes, r)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			flushCJK()
			asciiBuf.WriteRune(r)
		} else {
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return strings.Join(out, " ")
}

func extractTitle(path, content string) string {
	for _, line := range strings.Split(content, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# ") {
			return strings.TrimSpace(strings.TrimPrefix(t, "# "))
		}
	}
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func hashText(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

func encodeVec(v []float32) []byte {
	if len(v) == 0 {
		return nil
	}
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

func decodeVec(b []byte) []float32 {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil
	}
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

func vecNorm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func cosineSim(a []float32, normA float64, b []float32, normB float64) float64 {
	if len(a) == 0 || len(a) != len(b) || normA == 0 || normB == 0 {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot / (normA * normB)
}

func (e *Engine) loadVectorsFromDB() error {
	rows, err := e.db.Query(`SELECT path, scope, title, content, mod_time, embedding FROM memory_docs`)
	if err != nil {
		return err
	}
	defer rows.Close()

	loaded := make(map[string]memVec)
	for rows.Next() {
		var mv memVec
		var blob []byte
		if err := rows.Scan(&mv.Path, &mv.Scope, &mv.Title, &mv.Content, &mv.ModTime, &blob); err != nil {
			continue
		}
		if len(blob) > 0 {
			mv.Vec = decodeVec(blob)
			mv.Norm = vecNorm(mv.Vec)
		}
		loaded[mv.Path] = mv
	}
	e.mu.Lock()
	e.vecs = loaded
	e.mu.Unlock()
	return nil
}

// Sync 增量同步 data/ 下的所有记忆文件到 FTS5 与向量索引（内容哈希未变的文件直接跳过）。
func (e *Engine) Sync(ctx context.Context) (indexed int, err error) {
	if e.dataDir == "" {
		return 0, nil
	}
	type fileItem struct {
		rel   string
		abs   string
		scope string
	}
	var items []fileItem
	addFile := func(rel, scope string) {
		abs := filepath.Join(e.dataDir, rel)
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			items = append(items, fileItem{rel: rel, abs: abs, scope: scope})
		}
	}
	addFile("memory.md", "memory")
	addFile("AGENTS.md", "memory")

	walkDir := func(sub, scope string, recursive bool) {
		root := filepath.Join(e.dataDir, sub)
		if _, err := os.Stat(root); err != nil {
			return
		}
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if p != root && !recursive {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				return nil
			}
			rel, rerr := filepath.Rel(e.dataDir, p)
			if rerr == nil {
				items = append(items, fileItem{rel: filepath.ToSlash(rel), abs: p, scope: scope})
			}
			return nil
		})
	}
	walkDir("notebook", "notebook", false)
	walkDir(filepath.Join("notebook", "archive"), "archive", false)
	walkDir("skills", "skill", true)

	// 读取现有 hash
	existing := make(map[string]string)
	rows, qerr := e.db.Query(`SELECT path, content_hash FROM memory_docs`)
	if qerr == nil {
		for rows.Next() {
			var p, h string
			if rows.Scan(&p, &h) == nil {
				existing[p] = h
			}
		}
		rows.Close()
	}

	seen := make(map[string]bool, len(items))
	for _, it := range items {
		seen[it.rel] = true
		raw, rerr := os.ReadFile(it.abs)
		if rerr != nil {
			continue
		}
		content := string(raw)
		h := hashText(content)
		if existing[it.rel] == h {
			continue
		}
		info, _ := os.Stat(it.abs)
		modTime := time.Now().Format("2006-01-02 15:04")
		if info != nil {
			modTime = info.ModTime().Format("2006-01-02 15:04")
		}
		title := extractTitle(it.rel, content)
		tokens := TokenizeText(title + "\n" + content)

		var vec []float32
		if e.embed.Enabled() {
			snippetForEmbed := title + "\n" + truncateRunes(content, 1500)
			if v, verr := e.fetchEmbedding(ctx, snippetForEmbed); verr == nil {
				vec = v
			}
		}

		tx, terr := e.db.Begin()
		if terr != nil {
			continue
		}
		_, _ = tx.Exec(`INSERT INTO memory_docs(path, scope, title, content, content_hash, mod_time, embedding)
			VALUES(?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(path) DO UPDATE SET
				scope=excluded.scope, title=excluded.title, content=excluded.content,
				content_hash=excluded.content_hash, mod_time=excluded.mod_time, embedding=excluded.embedding`,
			it.rel, it.scope, title, content, h, modTime, encodeVec(vec))
		_, _ = tx.Exec(`DELETE FROM memory_docs_fts WHERE path = ?`, it.rel)
		_, _ = tx.Exec(`INSERT INTO memory_docs_fts(path, scope, title, tokens) VALUES(?, ?, ?, ?)`,
			it.rel, it.scope, TokenizeText(title), tokens)
		if tx.Commit() == nil {
			indexed++
			e.mu.Lock()
			e.vecs[it.rel] = memVec{
				Path: it.rel, Scope: it.scope, Title: title,
				Content: content, ModTime: modTime, Vec: vec, Norm: vecNorm(vec),
			}
			e.mu.Unlock()
		}
	}

	// 清理已删除的文件
	for p := range existing {
		if !seen[p] {
			_, _ = e.db.Exec(`DELETE FROM memory_docs WHERE path = ?`, p)
			_, _ = e.db.Exec(`DELETE FROM memory_docs_fts WHERE path = ?`, p)
			e.mu.Lock()
			delete(e.vecs, p)
			e.mu.Unlock()
		}
	}

	e.mu.Lock()
	e.lastSync = time.Now()
	e.mu.Unlock()
	return indexed, nil
}

// Search 执行 L1(FTS5 BM25) + L2(向量余弦相似度) RRF 融合检索。
func (e *Engine) Search(ctx context.Context, query, scope string, limit int) ([]Hit, error) {
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	e.mu.RLock()
	needSync := time.Since(e.lastSync) > 30*time.Second
	e.mu.RUnlock()
	if needSync {
		_, _ = e.Sync(ctx)
	}

	// 1. L1: FTS5 BM25 检索
	ftsRanks := make(map[string]int)
	qTokens := strings.Fields(TokenizeText(query))
	if len(qTokens) > 0 {
		// 使用 OR 组合，避免多词时过严导致 0 命中；BM25 会自然把命中词最多的排最前
		quoted := make([]string, 0, len(qTokens))
		for _, tok := range qTokens {
			if len(quoted) >= 24 {
				break
			}
			quoted = append(quoted, `"`+strings.ReplaceAll(tok, `"`, "")+`"`)
		}
		matchExpr := strings.Join(quoted, " OR ")
		sqlStr := `SELECT path FROM memory_docs_fts WHERE memory_docs_fts MATCH ?`
		args := []any{matchExpr}
		if scope != "" && scope != "all" {
			sqlStr += ` AND scope = ?`
			args = append(args, scope)
		}
		sqlStr += ` ORDER BY bm25(memory_docs_fts, 0.0, 0.0, 3.0, 1.0) LIMIT 30`
		if rows, err := e.db.QueryContext(ctx, sqlStr, args...); err == nil {
			rank := 1
			for rows.Next() {
				var p string
				if rows.Scan(&p) == nil {
					ftsRanks[p] = rank
					rank++
				}
			}
			rows.Close()
		}
	}

	// 2. L2: 纯 Go 内存余弦相似度检索（当配置了 Embedding 且存在向量时生效）
	vecRanks := make(map[string]int)
	if e.embed.Enabled() {
		if qVec, err := e.fetchEmbedding(ctx, query); err == nil && len(qVec) > 0 {
			qNorm := vecNorm(qVec)
			type scored struct {
				path string
				sim  float64
			}
			var list []scored
			e.mu.RLock()
			for p, mv := range e.vecs {
				if scope != "" && scope != "all" && mv.Scope != scope {
					continue
				}
				if len(mv.Vec) == 0 {
					continue
				}
				sim := cosineSim(qVec, qNorm, mv.Vec, mv.Norm)
				if sim > 0.25 {
					list = append(list, scored{path: p, sim: sim})
				}
			}
			e.mu.RUnlock()
			sort.Slice(list, func(i, j int) bool { return list[i].sim > list[j].sim })
			for i, it := range list {
				if i >= 30 {
					break
				}
				vecRanks[it.path] = i + 1
			}
		}
	}

	// 3. RRF（Reciprocal Rank Fusion, k=60）融合排序
	const rrfK = 60.0
	allPaths := make(map[string]struct{})
	for p := range ftsRanks {
		allPaths[p] = struct{}{}
	}
	for p := range vecRanks {
		allPaths[p] = struct{}{}
	}

	var hits []Hit
	e.mu.RLock()
	for p := range allPaths {
		mv, ok := e.vecs[p]
		if !ok {
			continue
		}
		var score float64
		hasFTS, hasVec := false, false
		if r, ok := ftsRanks[p]; ok {
			score += 1.0 / (rrfK + float64(r))
			hasFTS = true
		}
		if r, ok := vecRanks[p]; ok {
			score += 1.0 / (rrfK + float64(r))
			hasVec = true
		}
		src := "fts"
		if hasFTS && hasVec {
			src = "hybrid"
		} else if hasVec {
			src = "vector"
		}
		hits = append(hits, Hit{
			Path:    mv.Path,
			Scope:   mv.Scope,
			Title:   mv.Title,
			Snippet: buildSnippet(mv.Content, query, 180),
			Score:   math.Round(score*10000) / 10000,
			Source:  src,
			ModTime: mv.ModTime,
		})
	}
	e.mu.RUnlock()

	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func (e *Engine) fetchEmbedding(ctx context.Context, text string) ([]float32, error) {
	base := strings.TrimRight(e.embed.BaseURL, "/")
	url := base + "/embeddings"
	if !strings.HasSuffix(base, "/v1") && !strings.Contains(base, "/embeddings") {
		url = base + "/v1/embeddings"
	}
	body, _ := json.Marshal(map[string]any{
		"model": e.embed.Model,
		"input": text,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.embed.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.embed.APIKey)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("embedding status %d: %s", resp.StatusCode, string(b))
	}
	var parsed struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	if len(parsed.Data) == 0 {
		return nil, fmt.Errorf("empty embedding response")
	}
	return parsed.Data[0].Embedding, nil
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func buildSnippet(content, query string, maxRunes int) string {
	clean := strings.Join(strings.Fields(content), " ")
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	lowClean := strings.ToLower(clean)
	for _, kw := range strings.Fields(query) {
		idx := strings.Index(lowClean, strings.ToLower(kw))
		if idx >= 0 {
			runeIdx := len([]rune(clean[:idx]))
			start := runeIdx - 30
			if start < 0 {
				start = 0
			}
			end := start + maxRunes
			if end > len(runes) {
				end = len(runes)
			}
			prefix := ""
			if start > 0 {
				prefix = "..."
			}
			suffix := ""
			if end < len(runes) {
				suffix = "..."
			}
			return prefix + string(runes[start:end]) + suffix
		}
	}
	return string(runes[:maxRunes]) + "..."
}
