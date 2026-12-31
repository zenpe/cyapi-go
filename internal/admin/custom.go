package admin

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"

	"cyapi-go/internal/sourcecheck"
	"cyapi-go/internal/sources"
)

const customUploadBodyLimit = 4 << 20

type customSourceInput struct {
	Name           string `json:"name"`
	Content        string `json:"content"`
	ExpectedSHA256 string `json:"expectedSha256"`
}

type scriptMetadata struct {
	Name        string `json:"name,omitempty"`
	Version     string `json:"version,omitempty"`
	Author      string `json:"author,omitempty"`
	Description string `json:"description,omitempty"`
	Homepage    string `json:"homepage,omitempty"`
}

func decodeLimitedJSON(w http.ResponseWriter, r *http.Request, v any, maxBytes int64) error {
	media, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || media != "application/json" {
		return sourcecheck.ErrInvalid
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e = d.Decode(v); e != nil {
		var maxErr *http.MaxBytesError
		if errors.As(e, &maxErr) {
			return sources.ErrCustomLimit
		}
		return sourcecheck.ErrInvalid
	}
	if d.Decode(new(any)) != io.EOF {
		return sourcecheck.ErrInvalid
	}
	return nil
}

func parseScriptMetadata(content string) scriptMetadata {
	head := content
	if len(head) > 16<<10 {
		head = head[:16<<10]
	}
	var out scriptMetadata
	for _, rawLine := range strings.Split(head, "\n") {
		line := strings.TrimSpace(rawLine)
		at := strings.IndexByte(line, '@')
		if at < 0 {
			continue
		}
		rest := line[at+1:]
		for _, tag := range []string{"name", "version", "author", "description", "homepage"} {
			if !strings.HasPrefix(rest, tag) {
				continue
			}
			tail := rest[len(tag):]
			if tail == "" || (tail[0] != ' ' && tail[0] != '\t' && tail[0] != ':' && !strings.HasPrefix(tail, "：")) {
				continue
			}
			val := strings.TrimSpace(strings.TrimLeft(tail, " \t:："))
			val = strings.TrimSpace(strings.TrimSuffix(val, "*/"))
			if len(val) > 300 {
				val = val[:300]
			}
			switch tag {
			case "name":
				if out.Name == "" {
					out.Name = val
				}
			case "version":
				if out.Version == "" {
					out.Version = val
				}
			case "author":
				if out.Author == "" {
					out.Author = val
				}
			case "description":
				if out.Description == "" {
					out.Description = val
				}
			case "homepage":
				if out.Homepage == "" {
					out.Homepage = val
				}
			}
		}
	}
	return out
}

func (h *Handler) customFailure(w http.ResponseWriter, e error, isCreateAttempt bool) {
	var conflict *sources.CustomConflictError
	switch {
	case errors.As(e, &conflict):
		if isCreateAttempt && conflict.ExistingSHA256 != "" {
			reply(w, 409, map[string]any{
				"message":       "已存在同名自定义音源；如需覆盖原脚本，请再次确认",
				"exists":        true,
				"currentSha256": conflict.ExistingSHA256,
			})
			return
		}
		reply(w, 409, map[string]any{
			"message":       "该自定义音源已被其他会话修改或删除，请刷新后重试",
			"currentSha256": conflict.ExistingSHA256,
		})
	case errors.Is(e, sources.ErrBusy):
		reply(w, 409, map[string]any{"message": "音源目录正在执行同步或变更，请稍后重试"})
	case errors.Is(e, sources.ErrCustomNotFound):
		reply(w, 404, map[string]any{"message": "指定的音源不存在或已移除，请刷新列表"})
	case errors.Is(e, sources.ErrCustomLimit):
		reply(w, 413, map[string]any{"message": "超出自定义音源配额限制（单文件上限 2 MiB，最多 64 个 / 合计 16 MiB）"})
	case errors.Is(e, sources.ErrCustomInvalid), errors.Is(e, sourcecheck.ErrInvalid):
		reply(w, 400, map[string]any{"message": "脚本名称或内容无效：须为非空 UTF-8 编码的 .js 文件，且文件名不含路径分隔符"})
	case errors.Is(e, sources.ErrUnavailable):
		reply(w, 503, map[string]any{"message": "当前音源快照不可用或已损坏，请先运行音源同步修复"})
	default:
		h.failure(w, e)
	}
}

func (h *Handler) sourceContent(w http.ResponseWriter, r *http.Request) {
	if h.sources == nil {
		reply(w, 503, map[string]any{"message": "音源管理器未启用"})
		return
	}
	scriptPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if scriptPath == "" || len(scriptPath) > 1024 {
		h.customFailure(w, sources.ErrCustomInvalid, false)
		return
	}
	file, gen, content, e := h.sources.ReadScriptText(r.Context(), scriptPath, 8<<20)
	if e != nil {
		h.customFailure(w, e, false)
		return
	}
	isCustom := sources.IsCustomPath(file.Path)
	reply(w, 200, map[string]any{
		"path":       file.Path,
		"fileName":   path.Base(file.Path),
		"custom":     isCustom,
		"editable":   isCustom && file.Size <= sources.MaxCustomFileBytes,
		"generation": gen,
		"size":       file.Size,
		"sha256":     file.SHA256,
		"meta":       parseScriptMetadata(content),
		"content":    content,
	})
}

func (h *Handler) upsertCustomSource(w http.ResponseWriter, r *http.Request) {
	if h.sources == nil {
		reply(w, 503, map[string]any{"message": "音源管理器未启用"})
		return
	}
	var in customSourceInput
	if e := decodeLimitedJSON(w, r, &in, customUploadBodyLimit); e != nil {
		h.customFailure(w, e, false)
		return
	}
	res, e := h.sources.UpsertCustom(r.Context(), in.Name, []byte(in.Content), strings.TrimSpace(in.ExpectedSHA256))
	if e != nil {
		h.customFailure(w, e, strings.TrimSpace(in.ExpectedSHA256) == "")
		return
	}
	// Do not log script content: custom scripts may contain upstream keys or endpoints.
	h.log.Info("custom source saved",
		"actorId", h.userID(r),
		"name", res.Script.Name,
		"sha256", res.Script.SHA256,
		"size", res.Script.Size,
		"created", res.Created,
		"generation", res.Generation,
	)
	status := 200
	if res.Created {
		status = 201
	}
	reply(w, status, map[string]any{
		"generation": res.Generation,
		"created":    res.Created,
		"reused":     res.Reused,
		"script":     res.Script,
	})
}

func (h *Handler) deleteCustomSource(w http.ResponseWriter, r *http.Request) {
	if h.sources == nil {
		reply(w, 503, map[string]any{"message": "音源管理器未启用"})
		return
	}
	var in struct {
		ExpectedSHA256 string `json:"expectedSha256"`
	}
	if e := decode(w, r, &in); e != nil {
		h.customFailure(w, e, false)
		return
	}
	name := r.PathValue("name")
	gen, e := h.sources.DeleteCustom(r.Context(), name, strings.TrimSpace(in.ExpectedSHA256))
	if e != nil {
		h.customFailure(w, e, false)
		return
	}
	h.log.Info("custom source deleted",
		"actorId", h.userID(r),
		"name", name,
		"generation", gen,
	)
	reply(w, 200, map[string]any{
		"generation": gen,
		"message":    "自定义音源已删除",
	})
}
