package storage

import (
	"encoding/json"
	"testing"

	"weknora-tokendance/pkg/model"
)

func TestSyncTenantModelsFromParentPreservesBindings(t *testing.T) {
	for _, change := range []string{"rename", "change type", "remove"} {
		t.Run(change, func(t *testing.T) {
			s, _ := setupTestDB(t)
			ctx := t.Context()
			const rootID, deptID uint64 = 10001, 20001
			const oldURL = `{"base_url":"https://old.example/v1","api_key":"test-key"}`
			const newURL = `{"base_url":"https://new.example/v1","api_key":"test-key"}`
			root := []model.WeKnoraModel{
				{ID: "root-chat", TenantID: rootID, Name: "chat", Type: "KnowledgeQA", Parameters: oldURL, IsDefault: true},
				{ID: "root-alternate", TenantID: rootID, Name: "alternate", Type: "KnowledgeQA", Parameters: oldURL},
			}
			if err := s.db.Create(&root).Error; err != nil {
				t.Fatal(err)
			}

			syncModels := func() {
				t.Helper()
				if err := s.SyncTenantModelsFromParent(ctx, rootID, deptID); err != nil {
					t.Fatal(err)
				}
			}
			loadModel := func(name, kind string) model.WeKnoraModel {
				t.Helper()
				var rows []model.WeKnoraModel
				if err := s.db.Where("tenant_id = ? AND name = ? AND type = ?", deptID, name, kind).Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 {
					t.Fatalf("expected one %s/%s model, got %d", kind, name, len(rows))
				}
				return rows[0]
			}
			updateRoot := func(id string, updates map[string]any) {
				t.Helper()
				if err := s.db.Model(&model.WeKnoraModel{}).Where("id = ?", id).Updates(updates).Error; err != nil {
					t.Fatal(err)
				}
			}

			syncModels()
			oldID := loadModel("chat", "KnowledgeQA").ID
			altID := loadModel("alternate", "KnowledgeQA").ID
			updateRoot("root-chat", map[string]any{"parameters": newURL})
			syncModels()
			updated := loadModel("chat", "KnowledgeQA")
			var params map[string]string
			if err := json.Unmarshal([]byte(updated.Parameters), &params); err != nil {
				t.Fatal(err)
			}
			if updated.ID != oldID || params["base_url"] != "https://new.example/v1" || params["api_key"] != "test-key" {
				t.Fatalf("address update did not preserve the original ID and credential")
			}

			defaultName, defaultID := "alternate", altID
			switch change {
			case "rename":
				updateRoot("root-chat", map[string]any{"name": "renamed-chat"})
				defaultName, defaultID = "renamed-chat", ""
			case "change type":
				updateRoot("root-chat", map[string]any{"type": "Embedding"})
			case "remove":
				if err := s.db.Delete(&root[0]).Error; err != nil {
					t.Fatal(err)
				}
			}
			if change != "rename" {
				updateRoot("root-alternate", map[string]any{"is_default": true})
			}

			syncModels()
			replacementID := ""
			switch change {
			case "rename":
				replacementID = loadModel("renamed-chat", "KnowledgeQA").ID
				defaultID = replacementID
			case "change type":
				replacementID = loadModel("chat", "Embedding").ID
			}
			for range 2 {
				syncModels()
				var old model.WeKnoraModel
				if err := s.db.Where("tenant_id = ? AND id = ?", deptID, oldID).First(&old).Error; err != nil {
					t.Fatalf("bound model %s is no longer available: %v", oldID, err)
				}
				if old.Name != "chat" || old.Type != "KnowledgeQA" || old.Status != "active" || old.Parameters != updated.Parameters {
					t.Fatal("bound model no longer has its original configuration")
				}
				if loadModel("alternate", "KnowledgeQA").ID != altID {
					t.Fatal("matched model ID changed")
				}
				if (change == "rename" && loadModel("renamed-chat", "KnowledgeQA").ID != replacementID) ||
					(change == "change type" && loadModel("chat", "Embedding").ID != replacementID) {
					t.Fatal("new model ID changed after repeating the sync")
				}
				// Workspace fallback considers active models and prefers the default
				// flag when there is no workspace-level model preference.
				var defaults []model.WeKnoraModel
				if err := s.db.Where("tenant_id = ? AND type = ? AND status = ? AND is_default = ?", deptID, "KnowledgeQA", "active", true).Find(&defaults).Error; err != nil {
					t.Fatal(err)
				}
				if len(defaults) != 1 || defaults[0].ID != defaultID || defaults[0].Name != defaultName {
					t.Fatalf("expected %s to be the sole active chat default, found %d defaults", defaultName, len(defaults))
				}
			}
		})
	}
}
