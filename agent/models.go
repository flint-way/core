package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/charmbracelet/log"
	"github.com/flint-way/core/platform"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ModelStoreData 是持久化到 ~/.flintway/models.json 的模型配置结构。
type ModelStoreData struct {
	Current   string          `json:"current,omitempty"`
	Models    []string        `json:"models,omitempty"`
	Endpoints []ModelEndpoint `json:"endpoints,omitempty"`
	Groups    []ModelGroup    `json:"groups,omitempty"`
}

// ModelGroup 描述一个模型供应商/端点分组（如 DeepSeek、OpenRouter、本地 Ollama），
// 组内共享 BaseURL 与 APIKey，并挂载多个模型 ID。
type ModelGroup struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	BaseURL   string   `json:"base_url"`
	APIKey    string   `json:"api_key,omitempty"`
	HasAPIKey bool     `json:"has_api_key,omitempty"`
	Models    []string `json:"models"`
}

// ModelEndpoint 描述一个可用模型及其可选自定义端点配置。
type ModelEndpoint struct {
	Model     string `json:"model"`
	BaseURL   string `json:"base_url,omitempty"`
	APIKey    string `json:"api_key,omitempty"`
	HasAPIKey bool   `json:"has_api_key,omitempty"`
	Custom    bool   `json:"custom,omitempty"`
}

// parseAvailableModels 从环境变量解析默认可用模型列表：
// 保留 primary 与 envList 中的全部非空模型（去重保序）；
// 优先选中 primary，若 primary 为空则回退列表首个模型。
func parseAvailableModels(primary, envList string) (string, []string) {
	primary = strings.TrimSpace(primary)
	seen := make(map[string]bool)
	var all []string
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			all = append(all, m)
		}
	}
	add(primary)
	for _, item := range strings.Split(envList, ",") {
		add(item)
	}

	if len(all) == 0 {
		return "", nil
	}
	if primary != "" {
		return primary, all
	}
	return all[0], all
}

// AddModel 手动添加一个模型及其自定义端点 URL / APIKey（不受 free 过滤限制）。
func (a *Agent) AddModel(ep ModelEndpoint) error {
	model := strings.TrimSpace(ep.Model)
	if model == "" {
		return fmt.Errorf("模型名称不能为空")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
	if baseURL != "" {
		low := strings.ToLower(baseURL)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return fmt.Errorf("模型 URL 必须以 http:// 或 https:// 开头")
		}
	}
	apiKey := strings.TrimSpace(ep.APIKey)

	a.runMu.Lock()

	if a.modelEndpoints == nil {
		a.modelEndpoints = make(map[string]ModelEndpoint)
	}
	if apiKey == "" && ep.HasAPIKey {
		if prev, ok := a.modelEndpoints[model]; ok && prev.APIKey != "" {
			apiKey = prev.APIKey
		}
	}
	stored := ModelEndpoint{
		Model:     model,
		BaseURL:   baseURL,
		APIKey:    apiKey,
		HasAPIKey: apiKey != "",
		Custom:    true,
	}
	a.modelEndpoints[model] = stored

	found := false
	for _, m := range a.AvailableModels {
		if m == model {
			found = true
			break
		}
	}
	if !found {
		a.AvailableModels = append(a.AvailableModels, model)
	}

	if a.Model == "" {
		a.Model = model
	}
	if a.Model == model {
		a.applyModelEndpointLocked(model)
	}
	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return err
		}
	}
	return nil
}

// SetModel 运行时切换推理模型（自动加入可选列表，并切换对应自定义端点或还原默认端点）。
func (a *Agent) SetModel(model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("模型名称不能为空")
	}
	a.runMu.Lock()

	a.Model = model
	found := false
	for _, m := range a.AvailableModels {
		if m == model {
			found = true
			break
		}
	}
	if !found {
		a.AvailableModels = append([]string{model}, a.AvailableModels...)
	}

	a.applyModelEndpointLocked(model)
	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) applyModelEndpointLocked(model string) {
	if ep, ok := a.modelEndpoints[model]; ok && (ep.BaseURL != "" || ep.APIKey != "") {
		if !a.usingCustomEndpoint {
			a.defaultBaseURL = a.BaseUrl
			a.defaultAPIKey = a.ApiKey
		}
		if ep.BaseURL != "" {
			a.BaseUrl = ep.BaseURL
		} else {
			a.BaseUrl = a.defaultBaseURL
		}
		if ep.APIKey != "" {
			a.ApiKey = ep.APIKey
		} else {
			a.ApiKey = a.defaultAPIKey
		}
		a.usingCustomEndpoint = true
		return
	}

	if a.usingCustomEndpoint {
		a.BaseUrl = a.defaultBaseURL
		a.ApiKey = a.defaultAPIKey
		a.usingCustomEndpoint = false
	}
}

// RemoveModel 从可用列表与自定义端点中移除非当前使用的模型。
func (a *Agent) RemoveModel(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	a.runMu.Lock()

	if a.Model == model {
		a.runMu.Unlock()
		return false
	}
	removed := false
	next := make([]string, 0, len(a.AvailableModels))
	for _, m := range a.AvailableModels {
		if m == model {
			removed = true
			continue
		}
		next = append(next, m)
	}
	a.AvailableModels = next
	if a.modelEndpoints != nil {
		if _, ok := a.modelEndpoints[model]; ok {
			delete(a.modelEndpoints, model)
			removed = true
		}
	}
	var storePath string
	var storeBytes []byte
	var snapErr error
	if removed {
		storePath, storeBytes, snapErr = a.snapshotModelStoreLocked()
	}
	a.runMu.Unlock()

	if removed && storePath != "" && snapErr == nil {
		_ = writeModelStoreFile(storePath, storeBytes)
	}
	return removed
}

// GetModels 返回可用模型列表副本。
func (a *Agent) GetModels() []string {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	out := make([]string, len(a.AvailableModels))
	copy(out, a.AvailableModels)
	return out
}

// GetModelEndpoints 返回所有模型及脱敏后的端点配置（绝不返回 APIKey 明文）。
func (a *Agent) GetModelEndpoints() []ModelEndpoint {
	a.runMu.Lock()
	defer a.runMu.Unlock()

	out := make([]ModelEndpoint, 0, len(a.AvailableModels))
	for _, m := range a.AvailableModels {
		if ep, ok := a.modelEndpoints[m]; ok {
			out = append(out, ModelEndpoint{
				Model:     ep.Model,
				BaseURL:   ep.BaseURL,
				HasAPIKey: ep.HasAPIKey || ep.APIKey != "",
				Custom:    ep.Custom,
			})
			continue
		}
		out = append(out, ModelEndpoint{
			Model:   m,
			BaseURL: a.defaultBaseURL,
		})
	}
	return out
}

// FetchRemoteModels 向默认上游端点 GET /v1/models 拉取远端可用模型列表（去重排序）。
func (a *Agent) FetchRemoteModels(ctx context.Context) ([]string, error) {
	a.runMu.Lock()
	baseURL := a.defaultBaseURL
	if baseURL == "" {
		baseURL = a.BaseUrl
	}
	apiKey := a.defaultAPIKey
	if apiKey == "" {
		apiKey = a.ApiKey
	}
	a.runMu.Unlock()

	return a.FetchRemoteModelsFrom(ctx, baseURL, apiKey)
}

// FetchRemoteModelsFrom 向指定上游端点 GET /v1/models 拉取远端可用模型列表（去重排序）。
// 网络 IO 在不持有 runMu 的情况下执行，避免阻塞并发推理。
func (a *Agent) FetchRemoteModelsFrom(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("未配置 BASE_URL，无法拉取远端模型列表")
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}

	endpoint := buildOpenAIEndpoint(baseURL, "/v1/models")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("构造模型列表请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求远端模型列表失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取远端模型列表响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := redactAPIKey(strings.TrimSpace(string(body)), apiKey)
		if runes := []rune(snippet); len(runes) > 200 {
			snippet = string(runes[:200]) + "..."
		}
		if snippet == "" {
			return nil, fmt.Errorf("远端模型接口返回 HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("远端模型接口返回 HTTP %d: %s", resp.StatusCode, snippet)
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("解析远端模型列表失败: %w", err)
	}

	seen := make(map[string]bool)
	var models []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	for _, item := range payload.Data {
		add(item.ID)
	}
	for _, item := range payload.Models {
		if item.ID != "" {
			add(item.ID)
		} else {
			add(item.Name)
		}
	}
	sort.Strings(models)
	return models, nil
}

// SyncRemoteModels 拉取远端模型列表并增量合并到 AvailableModels（保留既有模型与自定义端点），启用持久化时自动落盘。
func (a *Agent) SyncRemoteModels(ctx context.Context) ([]string, error) {
	remote, err := a.FetchRemoteModels(ctx)
	if err != nil {
		return nil, err
	}

	a.runMu.Lock()

	seen := make(map[string]bool, len(a.AvailableModels))
	for _, m := range a.AvailableModels {
		seen[m] = true
	}
	for _, m := range remote {
		if !seen[m] {
			seen[m] = true
			a.AvailableModels = append(a.AvailableModels, m)
		}
	}
	if a.Model == "" && len(a.AvailableModels) > 0 {
		a.Model = a.AvailableModels[0]
	}

	out := make([]string, len(a.AvailableModels))
	copy(out, a.AvailableModels)
	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return nil, snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// EnableModelStore 启用模型列表与自定义端点的持久化存储（path 为空时默认 ~/.flintway/models.json）。
// 若文件已存在则加载并与当前环境变量模型配置合并恢复。
func (a *Agent) EnableModelStore(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		path = filepath.Join(platform.ConfigDir(), "models.json")
	}
	// 存量文件可能由旧版本以 0644/0755 写出（含 APIKey 明文）：
	// 加载时先收紧，不必等下一次保存（与 app securePrivateFile 同口径）。
	secureModelStoreFile(path)

	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取模型配置文件失败: %w", err)
	}

	var store ModelStoreData
	if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if uErr := json.Unmarshal(raw, &store); uErr != nil {
			return fmt.Errorf("解析模型配置文件失败: %w", uErr)
		}
	}

	a.runMu.Lock()
	defer a.runMu.Unlock()

	a.modelStorePath = path
	if err != nil {
		// 文件尚不存在，直接启用等待后续变更或显式 SaveModels 落盘
		return nil
	}

	if a.modelEndpoints == nil {
		a.modelEndpoints = make(map[string]ModelEndpoint)
	}
	for _, ep := range store.Endpoints {
		m := strings.TrimSpace(ep.Model)
		if m == "" {
			continue
		}
		a.modelEndpoints[m] = ModelEndpoint{
			Model:     m,
			BaseURL:   strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/"),
			APIKey:    strings.TrimSpace(ep.APIKey),
			HasAPIKey: strings.TrimSpace(ep.APIKey) != "",
			Custom:    true,
		}
	}

	if len(store.Groups) > 0 {
		a.modelGroups = make([]ModelGroup, 0, len(store.Groups))
		for _, g := range store.Groups {
			id := strings.TrimSpace(g.ID)
			name := strings.TrimSpace(g.Name)
			if id == "" || name == "" {
				continue
			}
			models := make([]string, 0, len(g.Models))
			for _, m := range g.Models {
				if m = strings.TrimSpace(m); m != "" {
					models = append(models, m)
				}
			}
			a.modelGroups = append(a.modelGroups, ModelGroup{
				ID:        id,
				Name:      name,
				BaseURL:   strings.TrimRight(strings.TrimSpace(g.BaseURL), "/"),
				APIKey:    strings.TrimSpace(g.APIKey),
				HasAPIKey: strings.TrimSpace(g.APIKey) != "",
				Models:    models,
			})
		}
	}

	seen := make(map[string]bool)
	merged := make([]string, 0, len(store.Models)+len(a.AvailableModels))
	addModel := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			merged = append(merged, m)
		}
	}
	for _, m := range store.Models {
		addModel(m)
	}
	for _, m := range a.AvailableModels {
		addModel(m)
	}
	a.AvailableModels = merged

	if cur := strings.TrimSpace(store.Current); cur != "" {
		a.Model = cur
		if !seen[cur] {
			a.AvailableModels = append([]string{cur}, a.AvailableModels...)
		}
	}
	if a.Model != "" {
		a.applyModelEndpointLocked(a.Model)
	}
	return nil
}

// ExportModelStoreData 返回模型列表、当前选中模型、自定义端点与分组的线程安全快照（保留 APIKey 供本地持久化）。
func (a *Agent) ExportModelStoreData() ModelStoreData {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	return a.buildModelStoreDataLocked()
}

// ImportModelStoreData 从内存快照恢复可用模型、自定义端点、模型分组与当前模型，
// 并应用当前选中模型端点，同时保持 modelStorePath 为空、不触发任何磁盘读取或写入。
func (a *Agent) ImportModelStoreData(data ModelStoreData) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()

	endpoints := make(map[string]ModelEndpoint)
	groups := make([]ModelGroup, 0, len(data.Groups))
	for _, g := range data.Groups {
		id := strings.TrimSpace(g.ID)
		name := strings.TrimSpace(g.Name)
		if id == "" || name == "" {
			continue
		}
		baseURL := strings.TrimRight(strings.TrimSpace(g.BaseURL), "/")
		apiKey := strings.TrimSpace(g.APIKey)
		seenModels := make(map[string]bool)
		models := make([]string, 0, len(g.Models))
		for _, m := range g.Models {
			m = strings.TrimSpace(m)
			if m != "" && !seenModels[m] {
				seenModels[m] = true
				models = append(models, m)
				endpoints[m] = ModelEndpoint{
					Model:     m,
					BaseURL:   baseURL,
					APIKey:    apiKey,
					HasAPIKey: apiKey != "",
					Custom:    true,
				}
			}
		}
		groups = append(groups, ModelGroup{
			ID:        id,
			Name:      name,
			BaseURL:   baseURL,
			APIKey:    apiKey,
			HasAPIKey: apiKey != "",
			Models:    models,
		})
	}

	for _, ep := range data.Endpoints {
		m := strings.TrimSpace(ep.Model)
		if m == "" {
			continue
		}
		baseURL := strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
		apiKey := strings.TrimSpace(ep.APIKey)
		endpoints[m] = ModelEndpoint{
			Model:     m,
			BaseURL:   baseURL,
			APIKey:    apiKey,
			HasAPIKey: apiKey != "",
			Custom:    true,
		}
	}

	a.modelEndpoints = endpoints
	a.modelGroups = groups

	seen := make(map[string]bool)
	merged := make([]string, 0, len(data.Models)+len(a.AvailableModels))
	addModel := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			merged = append(merged, m)
		}
	}
	for _, m := range data.Models {
		addModel(m)
	}
	for _, g := range groups {
		for _, m := range g.Models {
			addModel(m)
		}
	}
	for _, m := range a.AvailableModels {
		addModel(m)
	}
	a.AvailableModels = merged

	if cur := strings.TrimSpace(data.Current); cur != "" {
		a.Model = cur
		if !seen[cur] {
			a.AvailableModels = append([]string{cur}, a.AvailableModels...)
		}
	}
	a.applyModelEndpointLocked(a.Model)
	return nil
}

// SaveModels 将当前模型列表、选中模型及自定义端点显式持久化到磁盘。
func (a *Agent) SaveModels() error {
	a.runMu.Lock()
	storePath, storeBytes, err := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if err != nil {
		return err
	}
	if storePath == "" {
		return fmt.Errorf("未启用模型持久化存储")
	}
	return writeModelStoreFile(storePath, storeBytes)
}

func (a *Agent) buildModelStoreDataLocked() ModelStoreData {
	eps := make([]ModelEndpoint, 0, len(a.modelEndpoints))
	for _, ep := range a.modelEndpoints {
		if !ep.Custom {
			continue
		}
		eps = append(eps, ModelEndpoint{
			Model:     ep.Model,
			BaseURL:   ep.BaseURL,
			APIKey:    ep.APIKey,
			HasAPIKey: ep.APIKey != "",
			Custom:    true,
		})
	}
	sort.Slice(eps, func(i, j int) bool {
		return eps[i].Model < eps[j].Model
	})

	modelsCopy := make([]string, len(a.AvailableModels))
	copy(modelsCopy, a.AvailableModels)

	groupsCopy := make([]ModelGroup, 0, len(a.modelGroups))
	for _, g := range a.modelGroups {
		ms := make([]string, len(g.Models))
		copy(ms, g.Models)
		groupsCopy = append(groupsCopy, ModelGroup{
			ID:        g.ID,
			Name:      g.Name,
			BaseURL:   g.BaseURL,
			APIKey:    g.APIKey,
			HasAPIKey: g.APIKey != "",
			Models:    ms,
		})
	}

	return ModelStoreData{
		Current:   a.Model,
		Models:    modelsCopy,
		Endpoints: eps,
		Groups:    groupsCopy,
	}
}

func (a *Agent) snapshotModelStoreLocked() (string, []byte, error) {
	if a.modelStorePath == "" {
		return "", nil, nil
	}
	payload := a.buildModelStoreDataLocked()
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", nil, fmt.Errorf("序列化模型配置失败: %w", err)
	}
	return a.modelStorePath, data, nil
}

func writeModelStoreFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建模型配置目录失败: %w", err)
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("写入模型临时文件失败: %w", err)
	}
	// WriteFile 对已存在的 tmp 不改权限（上次崩溃残留的 0644 tmp 会被
	// rename 成 0644 的 models.json），落盘前显式收紧。
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("收紧模型临时文件权限失败: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("保存模型配置文件失败: %w", err)
	}
	// MkdirAll 不改已存在目录的权限，存量 0755 配置目录在此修正。
	secureModelStoreFile(path)
	return nil
}

// secureModelStoreFile 把已有的 models.json 收紧为 0600、其 flintway
// 配置目录收紧为 0700（旧版本以 0644/0755 写出的存量文件在加载/保存
// 时修正）。models.json 含 APIKey 明文，文件权限是唯一屏障。只动名为
// .flintway/flintway 的目录，避免误改用户自选路径的目录权限；文件本身
// 无论放哪都收紧。Windows 上 Chmod 仅映射只读位、无害；失败只记日志
// 不阻断加载/保存（与 app securePrivateFile 同口径）。
func secureModelStoreFile(path string) {
	if path == "" {
		return
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o600); err != nil {
			log.Warn("收紧模型配置文件权限失败", "path", path, "err", err)
		}
	}
	dir := filepath.Dir(path)
	if base := filepath.Base(dir); base == ".flintway" || base == "flintway" {
		if info, err := os.Stat(dir); err == nil && info.Mode().Perm()&0o077 != 0 {
			if err := os.Chmod(dir, 0o700); err != nil {
				log.Warn("收紧模型配置目录权限失败", "path", dir, "err", err)
			}
		}
	}
}

// redactAPIKey 避免上游错误正文把 API Key 明文回显到前端与日志。
func redactAPIKey(s, key string) string {
	key = strings.TrimSpace(key)
	if key == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "***MASKED***")
}

// GetModelGroups 返回脱敏后的模型分组列表（绝不返回 APIKey 明文）。
func (a *Agent) GetModelGroups() []ModelGroup {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	out := make([]ModelGroup, 0, len(a.modelGroups))
	for _, g := range a.modelGroups {
		ms := make([]string, len(g.Models))
		copy(ms, g.Models)
		out = append(out, ModelGroup{
			ID:        g.ID,
			Name:      g.Name,
			BaseURL:   g.BaseURL,
			HasAPIKey: g.APIKey != "" || g.HasAPIKey,
			Models:    ms,
		})
	}
	return out
}

// UpsertModelGroup 创建或更新一个模型供应商分组，并将其挂载的模型同步到 AvailableModels 与 modelEndpoints。
func (a *Agent) UpsertModelGroup(g ModelGroup) (ModelGroup, error) {
	name := strings.TrimSpace(g.Name)
	if name == "" {
		return ModelGroup{}, fmt.Errorf("模型组名称不能为空")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(g.BaseURL), "/")
	if baseURL != "" {
		low := strings.ToLower(baseURL)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return ModelGroup{}, fmt.Errorf("接口地址必须以 http:// 或 https:// 开头")
		}
	}
	id := strings.TrimSpace(g.ID)
	if id == "" {
		id = fmt.Sprintf("grp_%d", time.Now().UnixNano())
	}

	seen := make(map[string]bool)
	models := make([]string, 0, len(g.Models))
	for _, m := range g.Models {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			models = append(models, m)
		}
	}

	a.runMu.Lock()
	if a.modelEndpoints == nil {
		a.modelEndpoints = make(map[string]ModelEndpoint)
	}

	apiKey := strings.TrimSpace(g.APIKey)
	existingIdx := -1
	var prevModels []string
	for i, existing := range a.modelGroups {
		if existing.ID == id {
			existingIdx = i
			prevModels = existing.Models
			if apiKey == "" {
				apiKey = existing.APIKey
			}
			break
		}
	}

	// 若编辑时取消勾选了某些旧模型，且该模型不属于其他分组、也不是当前选中模型，则从可用列表中清理。
	otherGroupModels := make(map[string]bool)
	for i, existing := range a.modelGroups {
		if i == existingIdx {
			continue
		}
		for _, m := range existing.Models {
			otherGroupModels[m] = true
		}
	}
	for _, oldM := range prevModels {
		if !seen[oldM] && !otherGroupModels[oldM] && oldM != a.Model {
			a.removeModelLocked(oldM)
		}
	}

	stored := ModelGroup{
		ID:        id,
		Name:      name,
		BaseURL:   baseURL,
		APIKey:    apiKey,
		HasAPIKey: apiKey != "",
		Models:    models,
	}
	if existingIdx >= 0 {
		a.modelGroups[existingIdx] = stored
	} else {
		a.modelGroups = append(a.modelGroups, stored)
	}

	for _, m := range models {
		a.modelEndpoints[m] = ModelEndpoint{
			Model:     m,
			BaseURL:   baseURL,
			APIKey:    apiKey,
			HasAPIKey: apiKey != "",
			Custom:    true,
		}
		found := false
		for _, cur := range a.AvailableModels {
			if cur == m {
				found = true
				break
			}
		}
		if !found {
			a.AvailableModels = append(a.AvailableModels, m)
		}
		if a.Model == "" {
			a.Model = m
		}
		if a.Model == m {
			a.applyModelEndpointLocked(m)
		}
	}

	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return ModelGroup{}, snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return ModelGroup{}, err
		}
	}

	stored.APIKey = ""
	return stored, nil
}

// DeleteModelGroup 删除指定模型分组及其独享的非当前使用模型。
func (a *Agent) DeleteModelGroup(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("模型组 ID 不能为空")
	}

	a.runMu.Lock()
	idx := -1
	var removedModels []string
	for i, g := range a.modelGroups {
		if g.ID == id {
			idx = i
			removedModels = g.Models
			break
		}
	}
	if idx < 0 {
		a.runMu.Unlock()
		return fmt.Errorf("未找到模型组: %s", id)
	}
	a.modelGroups = append(a.modelGroups[:idx], a.modelGroups[idx+1:]...)

	otherGroupModels := make(map[string]bool)
	for _, g := range a.modelGroups {
		for _, m := range g.Models {
			otherGroupModels[m] = true
		}
	}
	for _, m := range removedModels {
		if !otherGroupModels[m] && m != a.Model {
			a.removeModelLocked(m)
		}
	}

	storePath, storeBytes, snapErr := a.snapshotModelStoreLocked()
	a.runMu.Unlock()

	if snapErr != nil {
		return snapErr
	}
	if storePath != "" {
		if err := writeModelStoreFile(storePath, storeBytes); err != nil {
			return err
		}
	}
	return nil
}

// FetchModelGroupRemote 使用指定模型组内保存的 BaseURL 与 APIKey 拉取远端模型列表。
func (a *Agent) FetchModelGroupRemote(ctx context.Context, id string) ([]string, error) {
	id = strings.TrimSpace(id)
	a.runMu.Lock()
	var baseURL, apiKey string
	found := false
	for _, g := range a.modelGroups {
		if g.ID == id {
			baseURL = g.BaseURL
			apiKey = g.APIKey
			found = true
			break
		}
	}
	if baseURL == "" {
		baseURL = a.defaultBaseURL
		if baseURL == "" {
			baseURL = a.BaseUrl
		}
	}
	if apiKey == "" && !found {
		apiKey = a.defaultAPIKey
		if apiKey == "" {
			apiKey = a.ApiKey
		}
	}
	a.runMu.Unlock()

	if !found {
		return nil, fmt.Errorf("未找到模型组: %s", id)
	}
	return a.FetchRemoteModelsFrom(ctx, baseURL, apiKey)
}

func (a *Agent) removeModelLocked(model string) {
	next := make([]string, 0, len(a.AvailableModels))
	for _, m := range a.AvailableModels {
		if m != model {
			next = append(next, m)
		}
	}
	a.AvailableModels = next
	if a.modelEndpoints != nil {
		delete(a.modelEndpoints, model)
	}
}
