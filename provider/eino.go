package provider

// Eino 模型组件适配已移除：三家厂商均由本包内自研薄适配层
// （anthropic.go / openai.go / gemini.go + transport.go）直接实现
// Provider 接口，不再依赖 eino-ext 模型组件与厂商 SDK。
// Eino 本体仍用于 agent 循环与编排（见 agent 包）。
// 本文件保留为占位，说明该演进，避免旧引用悬空。
