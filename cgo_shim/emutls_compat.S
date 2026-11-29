/* 兼容垫片：GCC 15+ 的 libstdc++ 改用原生 TLS，不再导出 __emutls_v.*。
   prebuilt 的 libduckdb_static.a（旧 ABI 编译）仍引用 std::once_flag 的两个
   emutls 变量。这里按 __emutls_object {size, align, ptr} 布局补出定义，
   由 libgcc 的 __emutls_get_address 正常分配线程本地存储。
   用 .weak 声明，避免 Go 把 CGO_LDFLAGS 重复追加多次时产生重复定义。 */

	.data
	.p2align 3
	.weak __emutls_v._ZSt11__once_call
__emutls_v._ZSt11__once_call:
	.quad 8
	.quad 8
	.quad 0

	.p2align 3
	.weak __emutls_v._ZSt15__once_callable
__emutls_v._ZSt15__once_callable:
	.quad 8
	.quad 8
	.quad 0
