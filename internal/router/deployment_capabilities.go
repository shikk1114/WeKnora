package router

import (
	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/sandbox"
	"github.com/Tencent/WeKnora/internal/sandbox/allocation"
)

func deploymentCapabilitiesFromRouter(params RouterParams) handler.DeploymentCapabilitiesData {
	return handler.BuildDeploymentCapabilities(handler.Edition, handler.DeploymentFeatureAvailability{
		Organizations: params.OrganizationHandler != nil,
		Agents:        params.CustomAgentHandler != nil,
		IM:            params.IMHandler != nil,
		// Match RegisterEmbedChannelRoutes: management routes depend on handler only.
		Embed: params.EmbedChannelHandler != nil,
		// Match RegisterMCPEndpointRoutes / RegisterMCPServerRoutes.
		MCPServer: params.MCPEndpointHandler != nil && params.MCPServer != nil && params.MCPEndpointService != nil,
		API:       params.TenantHandler != nil && params.TenantAPIKeyService != nil,
		MCP: params.MCPServiceHandler != nil &&
			params.MCPCredentialsHandler != nil &&
			params.MCPOAuthHandler != nil,
		WebSearch: params.WebSearchHandler != nil &&
			params.WebSearchProviderHandler != nil &&
			params.WebSearchCredentialsHandler != nil,
		VectorStore:           params.VectorStoreHandler != nil,
		Storage:               params.StorageBackendHandler != nil,
		Sandbox:               params.SandboxConfigHandler != nil,
		SandboxDocker:         sandbox.DockerBackendEnabled(),
		SandboxHost:           params.HostSandbox.Manager != nil,
		SandboxRemote:         params.SandboxConfigHandler != nil && !params.HostSandbox.Desktop,
		SandboxUserAllocation: allocation.UserModeAvailable(),
		// [local-folder] 二开：与连接器注册表使用同一个进程级开关，
		// 能力位不会和"实际能不能绑"出现两套真相。
		DatasourceLocalFolder: datasource.LocalFolderEnabled(),
	})
}
