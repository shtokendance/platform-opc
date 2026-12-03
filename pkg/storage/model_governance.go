package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"weknora-tokendance/pkg/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	AppWorkOPC = "workopc"
	AppCodeOPC = "codeopc"
)

func DefaultAllowedApps() []string {
	return []string{AppWorkOPC, AppCodeOPC}
}

func NormalizeAllowedApps(apps []string) ([]string, error) {
	seen := make(map[string]struct{}, 2)
	out := make([]string, 0, len(apps))
	for _, raw := range apps {
		v := strings.TrimSpace(raw)
		if v != AppWorkOPC && v != AppCodeOPC {
			return nil, fmt.Errorf("未知的应用枚举: %q", raw)
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *Storage) ListModelAppPolicies(ctx context.Context) (map[string][]string, error) {
	if s.stateDB == nil {
		return map[string][]string{}, nil
	}
	var rows []model.ModelAppPolicy
	if err := s.stateDB.WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, err
	}
	res := make(map[string][]string, len(rows))
	for _, row := range rows {
		var apps []string
		if json.Unmarshal([]byte(row.AllowedApps), &apps) == nil {
			res[row.ModelID] = apps
		}
	}
	return res, nil
}

func (s *Storage) UpsertModelAppPolicies(ctx context.Context, rootTenantID uint64, reqs []model.UpdateModelReq, actor string) error {
	if s.stateDB == nil {
		return nil
	}
	existing, err := s.ListModelAppPolicies(ctx)
	if err != nil {
		return err
	}

	var rootModels []model.WeKnoraModel
	if err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND deleted_at IS NULL", rootTenantID).
		Find(&rootModels).Error; err != nil {
		return err
	}
	idByNameType := make(map[string]string, len(rootModels))
	for _, m := range rootModels {
		idByNameType[m.Name+"|"+m.Type] = m.ID
	}

	now := time.Now()
	return s.stateDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, r := range reqs {
			modelID := strings.TrimSpace(r.ID)
			if modelID == "" {
				modelID = idByNameType[strings.TrimSpace(r.Name)+"|"+strings.TrimSpace(r.Type)]
			}
			if modelID == "" {
				continue
			}
			if r.Deleted {
				if err := tx.Where("model_id = ?", modelID).Delete(&model.ModelAppPolicy{}).Error; err != nil {
					return err
				}
				continue
			}
			if r.AllowedApps == nil {
				if _, exists := existing[modelID]; exists {
					continue
				}
				defBytes, _ := json.Marshal(DefaultAllowedApps())
				row := model.ModelAppPolicy{
					ModelID:     modelID,
					AllowedApps: string(defBytes),
					UpdatedBy:   actor,
					UpdatedAt:   now,
				}
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "model_id"}},
					DoUpdates: clause.AssignmentColumns([]string{"allowed_apps", "updated_by", "updated_at"}),
				}).Create(&row).Error; err != nil {
					return err
				}
				continue
			}
			normalized, nErr := NormalizeAllowedApps(*r.AllowedApps)
			if nErr != nil {
				return nErr
			}
			b, _ := json.Marshal(normalized)
			row := model.ModelAppPolicy{
				ModelID:     modelID,
				AllowedApps: string(b),
				UpdatedBy:   actor,
				UpdatedAt:   now,
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "model_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"allowed_apps", "updated_by", "updated_at"}),
			}).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
