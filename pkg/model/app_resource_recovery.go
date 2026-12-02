package model

import (
	"time"

	"github.com/google/uuid"
)

type AppResourceRecovery struct {
	ID              uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	ApplicationID   uuid.UUID  `gorm:"type:uuid;not null;uniqueIndex:app_recovery_target" json:"application_id"`
	AppSlug         string     `gorm:"size:40;not null" json:"app_slug"`
	AppName         string     `json:"app_name"`
	RequestedBy     string     `json:"requested_by"`
	Kind            string     `gorm:"size:24;not null;uniqueIndex:app_recovery_target" json:"kind"`
	Target          string     `gorm:"uniqueIndex:app_recovery_target" json:"-"`
	ResourceID      string     `json:"resource_id,omitempty"`
	SourceID        string     `json:"source_id,omitempty"`
	OriginalName    string     `json:"original_name"`
	RecoveryName    string     `json:"recovery_name,omitempty"`
	Host            string     `json:"-"`
	Port            uint16     `json:"-"`
	VolumeCreatedAt string     `json:"-"`
	DatabaseOID     uint32     `gorm:"column:database_oid" json:"-"`
	NodeID          string     `json:"-"`
	Root            string     `json:"-"`
	State           string     `gorm:"size:24;index;not null" json:"state"`
	AvailableAt     *time.Time `json:"available_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}
