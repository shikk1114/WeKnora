package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	werrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
)

// [local-folder] 二开：直接上传前的闸门。
// 绑定本地目录后，文档来源只有那个目录；再允许上传会让同一库里同时存在
// "原地引用"和"托管副本"，删除与同步语义会互相矛盾。
func (s *knowledgeService) rejectIfLocalFolderBound(ctx context.Context, kbID string) error {
	if filesvc.KnowledgeBaseHasLocalFolder(ctx, kbID) {
		return werrors.NewBadRequestError(
			"该知识库已绑定本地目录数据源，文档随目录同步更新，不能直接上传文件；如需上传请先解绑本地目录")
	}
	return nil
}

// [local-folder] 二开文件（新增，不改官方函数）：
// 登记"引用式"文档——文件留在用户目录，不复制、不改名、不改目录结构。
// 与 CreateKnowledgeFromFile 的差别：这里不读字节、不调 SaveFile，file_path 写虚拟路径，
// 解析任务照常入队，解析时由只读文件服务按数据源根目录解析出真实文件。
// 复用的官方能力：persistKnowledgeForCreation / attachCreationTags / documentProcessTaskOptions /
// resolveFileImportProcessConfig / 审计埋点，均为调用而非改写。
//
// RegisterExternalFile records a knowledge entry for a file that stays where the
// user keeps it (a local_folder data source).
//
// Unlike CreateKnowledgeFromFile this never reads the bytes and never calls
// SaveFile: file_path is a virtual "localfolder://<datasource>/<rel>" reference
// that the read-only file service resolves at parse/preview time. Because of
// that the row cannot be produced by CreateKnowledgeFromFile (which needs a
// multipart.FileHeader) and is written here instead.
//
// The row is inserted before the parse task is enqueued, so a scan that dies
// mid-way leaves a document that is visible but still pending, never a lost one.
func (s *knowledgeService) RegisterExternalFile(ctx context.Context, kbID string,
	ref types.ExternalFileRef, metadata map[string]string, tagIDs []string, channel string,
) (*types.Knowledge, error) {
	logger.Infof(ctx, "Registering external file: datasource=%s rel=%s", ref.DataSourceID, ref.RelPath)

	kb, err := s.kbService.GetKnowledgeBaseByID(ctx, kbID)
	if err != nil {
		logger.Errorf(ctx, "Failed to get knowledge base: %v", err)
		return nil, err
	}
	if kb.Type == types.KnowledgeBaseTypeFAQ {
		return nil, werrors.NewBadRequestError("FAQ 知识库不支持文件同步，请使用 FAQ 导入功能")
	}

	fileName := strings.TrimSpace(ref.FileName)
	if fileName == "" {
		fileName = ref.RelPath
	}
	safeFilename, ok := secutils.ValidateInput(fileName)
	if !ok {
		logger.Errorf(ctx, "Invalid filename: %s", fileName)
		return nil, werrors.NewValidationError("文件名包含非法字符")
	}
	if IsVideoType(getFileType(safeFilename)) {
		return nil, werrors.NewBadRequestError("暂不支持上传视频文件")
	}
	if !isValidFileType(safeFilename) {
		return nil, ErrInvalidFileType
	}

	folderPath := ""
	if ref.FolderPath != "" {
		safeFolder, folderValid := secutils.ValidateInput(ref.FolderPath)
		if !folderValid {
			return nil, werrors.NewValidationError("文件夹路径包含非法字符")
		}
		folderPath = types.NormalizeKnowledgeFolderPath(safeFolder)
	}

	tenantID := ctx.Value(types.TenantIDContextKey).(uint64)

	// [local-folder] 二开：先确认这个数据源确实属于当前知识库与租户，再写引用。
	// 数据源仓库按 id 查询、不带租户条件，这道校验是唯一的归属关卡。
	if err := filesvc.VerifyLocalFolderReference(ctx, ref.DataSourceID, kbID, tenantID); err != nil {
		logger.Errorf(ctx, "Refused to register external file: %v", err)
		return nil, err
	}

	// The virtual path is the only pointer to the user's file. BuildLocalFolderPath
	// rejects values that could escape the bound root.
	filePath, err := filesvc.BuildLocalFolderPath(ref.DataSourceID, ref.RelPath)
	if err != nil {
		return nil, werrors.NewBadRequestError("本地文件路径非法: " + err.Error())
	}

	// Re-registering the same file under the same data source is idempotent: the
	// caller (datasource sync) decides whether that counts as "unchanged" or as a
	// replacement, and ReplaceKnowledgeFromDataSource handles the latter.
	existing, err := s.repo.FindByDataSourceExternalID(ctx, tenantID, kbID, ref.DataSourceID, ref.RelPath)
	if err != nil {
		logger.Errorf(ctx, "Failed to look up existing external file: %v", err)
		return nil, err
	}
	if existing != nil {
		return existing, types.NewDuplicateFileError(existing)
	}

	var metadataJSON types.JSON
	if len(metadata) > 0 {
		metadataBytes, mErr := json.Marshal(metadata)
		if mErr != nil {
			return nil, mErr
		}
		metadataJSON = types.JSON(metadataBytes)
	}

	fileType := getFileType(safeFilename)
	knowledge := &types.Knowledge{
		ID:               uuid.New().String(),
		TenantID:         tenantID,
		KnowledgeBaseID:  kbID,
		Type:             "file",
		Channel:          defaultChannel(channel),
		Title:            safeFilename,
		FileName:         safeFilename,
		FolderPath:       folderPath,
		FileType:         fileType,
		FileSize:         ref.Size,
		FileHash:         calculateStr(filePath),
		FilePath:         filePath,
		ParseStatus:      "pending",
		EnableStatus:     "disabled",
		CreatedAt:        time.Now(),
		UpdatedAt:        time.Now(),
		EmbeddingModelID: kb.EmbeddingModelID,
		Metadata:         metadataJSON,
	}

	eff, err := resolveFileImportProcessConfig(ctx, kb, fileType, nil, nil)
	if err != nil {
		return nil, err
	}

	if err := s.persistKnowledgeForCreation(ctx, knowledge, nil); err != nil {
		logger.Errorf(ctx, "Failed to create external knowledge record: %v", err)
		return nil, err
	}
	if err := s.attachCreationTags(ctx, knowledge, tagIDs, nil); err != nil {
		logger.Errorf(ctx, "Failed to set knowledge tags, knowledge ID: %s, error: %v", knowledge.ID, err)
		return nil, err
	}

	questionCount := eff.QuestionGenerationConfig.QuestionCount
	if questionCount <= 0 {
		questionCount = 3
	}
	lang := types.LanguageFromContextOrDefault(ctx)
	taskPayload := types.DocumentProcessPayload{
		TenantID:                 tenantID,
		KnowledgeID:              knowledge.ID,
		KnowledgeBaseID:          kbID,
		FilePath:                 filePath,
		FileName:                 safeFilename,
		FileType:                 fileType,
		EnableMultimodel:         eff.EnableMultimodel,
		EnableQuestionGeneration: eff.QuestionGenerationConfig.Enabled,
		QuestionCount:            questionCount,
		Language:                 lang,
	}
	langfuse.InjectTracing(ctx, &taskPayload)
	payloadBytes, err := json.Marshal(taskPayload)
	if err != nil {
		logger.Errorf(ctx, "Failed to marshal external process task payload: %v", err)
		s.markKnowledgeEnqueueFailed(ctx, knowledge)
		return knowledge, nil
	}

	task := asynq.NewTask(types.TypeDocumentProcess, payloadBytes,
		documentProcessTaskOptions(s.config, asynq.MaxRetry(3))...)
	info, err := s.task.Enqueue(task)
	if err != nil {
		logger.Errorf(ctx, "Failed to enqueue external process task: %v", err)
		s.markKnowledgeEnqueueFailed(ctx, knowledge)
		recordKBActivity(ctx, s.audit, tenantID, kbID, types.AuditActionKnowledgeCreated,
			"knowledge", knowledge.ID, types.AuditOutcomeFailed, map[string]any{
				"title": knowledge.Title, "source_type": "local_folder", "file_type": knowledge.FileType,
				"processing_status": "failed", "failure_stage": "enqueue",
			})
		return knowledge, nil
	}
	recordKBActivity(ctx, s.audit, tenantID, kbID, types.AuditActionKnowledgeCreated,
		"knowledge", knowledge.ID, types.AuditOutcomeAccepted, map[string]any{
			"title": knowledge.Title, "source_type": "local_folder", "file_type": knowledge.FileType,
			"processing_status": "pending", "task_id": info.ID, "trigger": kbActivityTrigger(ctx),
		})
	logger.Infof(ctx, "Enqueued external process task: id=%s knowledge_id=%s path=%s",
		info.ID, knowledge.ID, filePath)

	return knowledge, nil
}
