package agent

import (
	"github.com/flint-way/core/agent/model"
	"time"
)

type ModelHealth = model.ModelHealth
type FailoverEvent = model.FailoverEvent
type ModelRouter = model.ModelRouter

var NewModelRouter = model.NewModelRouter

// EnableModelFailover 启用多模型健康路由与自动故障转移。
func (a *Agent) EnableModelFailover(cooldown time.Duration) {
	if a.Router == nil {
		a.Router = NewModelRouter(cooldown)
		return
	}
	a.Router.SetEnabled(true)
	if cooldown > 0 {
		a.Router.SetCooldown(cooldown)
	}
}

// GetModelHealth 返回当前已配置模型的健康度与熔断状态列表。
func (a *Agent) GetModelHealth() []ModelHealth {
	if a.Router == nil {
		return nil
	}
	models := a.GetModels()
	if a.Model != "" {
		models = append([]string{a.Model}, models...)
	}
	return a.Router.Snapshot(models)
}

// resolveModelEndpoint 在已持有 runMu 的情况下解析指定模型的 BaseURL 与 ApiKey。
func (a *Agent) resolveModelEndpoint(model string) (string, string) {
	baseURL := a.defaultBaseURL
	if baseURL == "" {
		baseURL = a.BaseUrl
	}
	apiKey := a.defaultAPIKey
	if apiKey == "" {
		apiKey = a.ApiKey
	}
	if ep, ok := a.modelEndpoints[model]; ok {
		if ep.BaseURL != "" {
			baseURL = ep.BaseURL
		}
		if ep.APIKey != "" {
			apiKey = ep.APIKey
		}
	}
	return baseURL, apiKey
}
