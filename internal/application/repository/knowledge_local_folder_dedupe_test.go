package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// [local-folder] 二开测试：本地目录引用文档不得参与"上传去重"，
// 否则用户之后正常上传一个同名同大小、但内容不同的文件会被误判为已存在。
func TestCheckKnowledgeExists_IgnoresLocalFolderReferences(t *testing.T) {
	db := setupKnowledgeTestDB(t)
	repo := NewKnowledgeRepository(db).(*knowledgeRepository)
	ctx := context.Background()

	const tenantID uint64 = 60
	kbID := uuid.New().String()

	insert := func(filePath, fileName string) {
		require.NoError(t, db.Exec(`
			INSERT INTO knowledges
			  (id, tenant_id, knowledge_base_id, type, title, file_name, file_size, file_type,
			   file_path, parse_status)
			VALUES (?, ?, ?, 'file', ?, ?, 1024, 'pdf', ?, 'completed')
		`, uuid.New().String(), tenantID, kbID, fileName, fileName, filePath).Error)
	}

	// 引用文档：同名同大小，虚拟路径。
	insert("localfolder://ds-1/合同/2024.pdf", "2024.pdf")
	// 对照：普通自存文档，同名同大小。
	insert("local://1/k2/2024.pdf", "2024.pdf")

	// 不带 FileHash：走"文件名 + 大小 + 类型"这条最容易误伤的分支。
	params := &types.KnowledgeCheckParams{
		Type:     "file",
		FileName: "2024.pdf",
		FileType: "pdf",
		FileSize: 1024,
	}
	exists, found, err := repo.CheckKnowledgeExists(ctx, tenantID, kbID, params)
	require.NoError(t, err)
	require.True(t, exists, "自存文档仍应命中去重")
	require.NotNil(t, found)
	assert.NotContains(t, found.FilePath, "localfolder://", "命中的必须是自存文档，而不是引用文档")

	// 只放引用文档的另一个知识库：不应命中任何重复。
	otherKB := uuid.New().String()
	require.NoError(t, db.Exec(`
		INSERT INTO knowledges
		  (id, tenant_id, knowledge_base_id, type, title, file_name, file_size, file_type,
		   file_path, parse_status)
		VALUES (?, ?, ?, 'file', '2024.pdf', '2024.pdf', 1024, 'pdf',
		        'localfolder://ds-1/合同/2024.pdf', 'completed')
	`, uuid.New().String(), tenantID, otherKB).Error)

	exists, found, err = repo.CheckKnowledgeExists(ctx, tenantID, otherKB, params)
	require.NoError(t, err)
	assert.False(t, exists, "引用文档不得阻止同名同大小的新上传")
	assert.Nil(t, found)
}
