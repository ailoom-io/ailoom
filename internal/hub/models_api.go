package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// maxModelUploadBytes 限制单次模型上传体积上限（64 GiB，流式落盘不占内存）。
	maxModelUploadBytes = 64 << 30
)

var validModelFormats = map[string]bool{
	"gguf":        true,
	"safetensors": true,
	"onnx":        true,
	"ollama":      true,
	"custom":      true,
}

func normalizeModelFormat(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		return "gguf", nil
	}
	if !validModelFormats[f] {
		return "", fmt.Errorf("unsupported model format %q (gguf|safetensors|onnx|ollama|custom)", raw)
	}
	return f, nil
}

func normalizeEngineName(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "llamacpp", "llama.cpp", "llama_cpp":
		return "llama_cpp"
	case "lmstudio", "lm-studio", "lm_studio":
		return "lmstudio"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// compatibleEngines 返回指定模型格式支持的推理引擎列表。
func compatibleEngines(format string) []string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "gguf":
		return []string{"llama_cpp", "ollama", "lmstudio"}
	case "safetensors":
		return []string{"vllm", "triton", "custom"}
	case "onnx":
		return []string{"triton", "custom"}
	case "ollama":
		return []string{"ollama"}
	default:
		return []string{"vllm", "ollama", "triton", "llama_cpp", "lmstudio", "custom"}
	}
}

// isEngineCompatible 校验部署引擎是否兼容模型权重格式；engine 为空时放行。
func isEngineCompatible(format, engine string) bool {
	eng := normalizeEngineName(engine)
	if eng == "" || format == "" || format == "custom" {
		return true
	}
	for _, allowed := range compatibleEngines(format) {
		if allowed == eng {
			return true
		}
	}
	return false
}

// detectSourceType 根据模型来源地址自动识别托管源（HuggingFace / HF-Mirror / ModelScope / 直链 / 本地）。
func detectSourceType(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "local"
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "url"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case strings.Contains(host, "hf-mirror.com"):
		return "hf_mirror"
	case strings.Contains(host, "huggingface.co"):
		return "huggingface"
	case strings.Contains(host, "modelscope.cn"):
		return "modelscope"
	default:
		return "url"
	}
}

func (s *Server) hubModelsDir() string {
	if s.cfg.DBFile != "" {
		return filepath.Join(filepath.Dir(s.cfg.DBFile), "models")
	}
	if s.cfg.StateFile != "" {
		return filepath.Join(filepath.Dir(s.cfg.StateFile), "models")
	}
	return filepath.Join("data", "models")
}

func sanitizeUploadFileName(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == string(os.PathSeparator) {
		return "model.bin"
	}
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "model.bin"
	}
	return out
}

func (s *Server) handleAdminModels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"models": s.store.ListModels()})
	case http.MethodPost:
		var m RegisteredModel
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&m); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		m.Name = strings.TrimSpace(m.Name)
		if m.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model name is required"})
			return
		}
		if m.Version == "" {
			m.Version = "v1.0.0"
		}
		format, err := normalizeModelFormat(m.Format)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		m.Format = format
		m.SourceURL = strings.TrimSpace(m.SourceURL)
		if strings.TrimSpace(m.SourceType) == "" {
			m.SourceType = detectSourceType(m.SourceURL)
		}
		m.SHA256 = strings.ToLower(strings.TrimSpace(m.SHA256))
		created := s.store.AddModel(m)
		s.logger.Infof("registered model id=%s name=%s version=%s format=%s source=%s",
			created.ID, created.Name, created.Version, created.Format, created.SourceType)
		writeJSON(w, http.StatusCreated, created)
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
			return
		}
		model, exists := s.store.GetModel(id)
		if !exists || !s.store.DeleteModel(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "model not found"})
			return
		}
		if model.SourceType == "upload" {
			_ = os.RemoveAll(filepath.Join(s.hubModelsDir(), model.ID))
		}
		s.logger.Infof("deleted model id=%s", id)
		writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleUploadModel 流式接收模型文件上传，边写磁盘边计算 SHA-256，不把大文件读入内存。
func (s *Server) handleUploadModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxModelUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "multipart/form-data required: " + err.Error()})
		return
	}

	var name, version, rawFormat, description, fileName, shaHex string
	var sizeBytes int64
	modelID := "mdl-" + shortRandID()
	destDir := filepath.Join(s.hubModelsDir(), modelID)
	var savedPath string

	cleanup := func() {
		_ = os.RemoveAll(destDir)
	}

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			cleanup()
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read multipart: " + err.Error()})
			return
		}
		field := part.FormName()
		if field == "file" {
			fileName = sanitizeUploadFileName(part.FileName())
			if err := os.MkdirAll(destDir, 0755); err != nil {
				_ = part.Close()
				cleanup()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "prepare model dir: " + err.Error()})
				return
			}
			partPath := filepath.Join(destDir, fileName+".part")
			finalPath := filepath.Join(destDir, fileName)
			f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				_ = part.Close()
				cleanup()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "create model file: " + err.Error()})
				return
			}
			hasher := sha256.New()
			n, copyErr := io.Copy(io.MultiWriter(f, hasher), part)
			closeErr := f.Close()
			_ = part.Close()
			if copyErr != nil || closeErr != nil {
				cleanup()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save uploaded file failed"})
				return
			}
			if err := os.Rename(partPath, finalPath); err != nil {
				cleanup()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "finalize uploaded file: " + err.Error()})
				return
			}
			sizeBytes = n
			shaHex = hex.EncodeToString(hasher.Sum(nil))
			savedPath = finalPath
			continue
		}

		valBytes, _ := io.ReadAll(io.LimitReader(part, 64<<10))
		_ = part.Close()
		val := strings.TrimSpace(string(valBytes))
		switch field {
		case "name":
			name = val
		case "version":
			version = val
		case "format":
			rawFormat = val
		case "description":
			description = val
		}
	}

	if savedPath == "" {
		cleanup()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file field is required"})
		return
	}
	if name == "" {
		name = strings.TrimSuffix(fileName, filepath.Ext(fileName))
	}
	if version == "" {
		version = "v1.0.0"
	}
	if rawFormat == "" {
		switch strings.ToLower(filepath.Ext(fileName)) {
		case ".gguf":
			rawFormat = "gguf"
		case ".safetensors":
			rawFormat = "safetensors"
		case ".onnx":
			rawFormat = "onnx"
		default:
			rawFormat = "custom"
		}
	}
	format, err := normalizeModelFormat(rawFormat)
	if err != nil {
		cleanup()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	created := s.store.AddModel(RegisteredModel{
		ID:          modelID,
		Name:        name,
		Version:     version,
		Format:      format,
		SourceType:  "upload",
		SourceURL:   "/api/v1/models/download?id=" + modelID,
		SHA256:      shaHex,
		SizeBytes:   sizeBytes,
		FileName:    fileName,
		Description: description,
	})
	s.logger.Infof("uploaded model id=%s name=%s format=%s size=%d sha256=%s",
		created.ID, created.Name, created.Format, created.SizeBytes, created.SHA256)
	writeJSON(w, http.StatusCreated, created)
}

// handleDownloadModel 提供已上传模型文件的流式下载（支持 Range 断点续传）。
func (s *Server) handleDownloadModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	id := r.URL.Query().Get("id")
	model, ok := s.store.GetModel(id)
	if !ok || model.SourceType != "upload" || model.FileName == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "uploaded model file not found"})
		return
	}
	fullPath := filepath.Join(s.hubModelsDir(), model.ID, filepath.Base(model.FileName))
	if _, err := os.Stat(fullPath); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "model file missing on disk"})
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", model.FileName))
	if model.SHA256 != "" {
		w.Header().Set("X-AILoom-SHA256", model.SHA256)
	}
	http.ServeFile(w, r, fullPath)
}

type resolvedModelMeta struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Format     string `json:"format"`
	SourceType string `json:"source_type"`
	SHA256     string `json:"sha256,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	Message    string `json:"message,omitempty"`
}

func isHexSHA256(s string) bool {
	s = strings.Trim(strings.TrimSpace(s), "\"")
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// parseModelURLMetadata 从粘贴的 HuggingFace / HF-Mirror / ModelScope / 直链中自动解析名称、版本、格式与来源。
func parseModelURLMetadata(rawURL string) (resolvedModelMeta, string) {
	rawURL = strings.TrimSpace(rawURL)
	meta := resolvedModelMeta{
		Version:    "v1.0.0",
		Format:     "safetensors",
		SourceType: detectSourceType(rawURL),
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return meta, ""
	}
	host := strings.ToLower(u.Hostname())
	segs := make([]string, 0)
	for _, s := range strings.Split(strings.Trim(u.Path, "/"), "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	lowerPath := strings.ToLower(u.Path)
	downloadURL := rawURL

	// 1. 按文件扩展名或 URL 关键词判断格式
	switch {
	case strings.HasSuffix(lowerPath, ".gguf") || strings.Contains(lowerPath, "gguf"):
		meta.Format = "gguf"
	case strings.HasSuffix(lowerPath, ".onnx") || strings.Contains(lowerPath, "onnx"):
		meta.Format = "onnx"
	case strings.Contains(host, "ollama.com"):
		meta.Format = "ollama"
		meta.SourceType = "url"
	case strings.HasSuffix(lowerPath, ".safetensors"):
		meta.Format = "safetensors"
	case strings.HasSuffix(lowerPath, ".bin") || strings.HasSuffix(lowerPath, ".pt"):
		meta.Format = "custom"
	default:
		meta.Format = "safetensors"
	}

	// 2. 提取名称与版本（支持单文件直链与仓库主页链接）
	lastSeg := ""
	if len(segs) > 0 {
		lastSeg = segs[len(segs)-1]
	}
	ext := strings.ToLower(filepath.Ext(lastSeg))
	isFile := ext == ".gguf" || ext == ".onnx" || ext == ".safetensors" || ext == ".bin" || ext == ".pt"

	if strings.Contains(host, "huggingface.co") || strings.Contains(host, "hf-mirror.com") {
		downloadURL = strings.Replace(rawURL, "/blob/", "/resolve/", 1)
		if isFile {
			meta.Name = strings.TrimSuffix(lastSeg, filepath.Ext(lastSeg))
		} else if len(segs) >= 2 {
			meta.Name = segs[0] + "/" + segs[1]
		}
		for i, s := range segs {
			if (s == "blob" || s == "resolve" || s == "tree") && i+1 < len(segs) {
				meta.Version = segs[i+1]
				break
			}
		}
	} else if strings.Contains(host, "modelscope.cn") {
		downloadURL = strings.Replace(rawURL, "/file/view/", "/resolve/", 1)
		if isFile {
			meta.Name = strings.TrimSuffix(lastSeg, filepath.Ext(lastSeg))
		} else if len(segs) >= 3 && segs[0] == "models" {
			meta.Name = segs[1] + "/" + segs[2]
		} else if len(segs) >= 2 {
			meta.Name = segs[0] + "/" + segs[1]
		}
		for i, s := range segs {
			if (s == "view" || s == "resolve") && i+1 < len(segs) {
				meta.Version = segs[i+1]
				break
			}
		}
	} else if strings.Contains(host, "ollama.com") && len(segs) >= 2 && segs[0] == "library" {
		meta.Name = segs[1]
	} else if lastSeg != "" {
		meta.Name = strings.TrimSuffix(lastSeg, filepath.Ext(lastSeg))
	}

	return meta, downloadURL
}

// handleResolveModelURL 解析用户粘贴的模型链接，并在可访问时通过 HEAD 探测文件体积与 LFS SHA-256。
func (s *Server) handleResolveModelURL(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.URL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url is required"})
		return
	}
	meta, downloadURL := parseModelURLMetadata(req.URL)

	// 仅对合法且通过 SSRF 元数据校验的单文件直链做轻量 HEAD 探测（3s 超时）。
	ext := strings.ToLower(filepath.Ext(strings.Split(downloadURL, "?")[0]))
	if validateOutboundURL(downloadURL) == nil && (ext == ".gguf" || ext == ".onnx" || ext == ".safetensors" || ext == ".bin") {
		probeCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		headReq, err := http.NewRequestWithContext(probeCtx, http.MethodHead, downloadURL, nil)
		if err == nil {
			client := &http.Client{
				Timeout: 3 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			if resp, err := client.Do(headReq); err == nil {
				_ = resp.Body.Close()
				if etag := strings.Trim(resp.Header.Get("X-Linked-Etag"), "\""); isHexSHA256(etag) {
					meta.SHA256 = strings.ToLower(etag)
				} else if etag := strings.Trim(resp.Header.Get("ETag"), "\""); isHexSHA256(etag) {
					meta.SHA256 = strings.ToLower(etag)
				}
				if sz := resp.Header.Get("X-Linked-Size"); sz != "" {
					if n, err := strconv.ParseInt(sz, 10, 64); err == nil && n > 0 {
						meta.SizeBytes = n
					}
				} else if resp.ContentLength > 0 {
					meta.SizeBytes = resp.ContentLength
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, meta)
}
