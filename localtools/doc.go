// Package localtools 是 cli/app 共用的本地工具集：文件读写与沙箱、
// 路径守卫（ValidateSafeReadPath/ValidateSafeWritePath）、命令执行与
// 进程树回收（PrepareProcessTree）、代码搜索、HTTP/联网搜索、Git/OS
// 检查等。历史上 cli 与 app 各维护一份副本并已分叉（cli 缺路径守卫与
// 进程树回收），现统一收口于此，安全修复只改一处、两端同时生效。
//
// 边界：agent 内核禁止 import 本包（见 import_guard_test.go 的守卫
// 测试）。工具由 cli/app 在组装期构造并注入 agent，内核保持与本地
// 文件系统/进程实现解耦；app 专属的 PC 管家、后台任务等工具仍留在
// app/internal/tools，只引用本包的守卫与进程树能力。
package localtools
