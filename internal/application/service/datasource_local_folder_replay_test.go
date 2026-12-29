package service

// [local-folder] DT-7 的退避策略单测已迁到 internal/datasource/localfolder_replay_test.go。
//
// 原因：service 包在 Windows 上跑不了 go test——测试二进制的链接阶段会尝试链接
// 官方预编译的 libduckdb_static.a，与本地 GCC 16.2 UCRT 的 emutls ABI 不兼容
// （undefined reference to `__emutls_v._ZSt11__once_call`）。把纯计算与元数据
// 读写的 helper 收到 internal/datasource 后，那部分策略就能真正被单测覆盖，
// 这个包只需保证编译与 go vet 干净。
