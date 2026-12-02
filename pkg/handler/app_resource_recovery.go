package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"weknora-tokendance/pkg/deploy"
	"weknora-tokendance/pkg/model"
)

const (
	recoveryRetained    = "retained"
	recoveryPending     = "pending"
	recoveryQuarantined = "quarantined"
	recoveryPurged      = "purged"
)

func recoveryAvailableAt() *time.Time {
	days, err := strconv.Atoi(os.Getenv("OPC_APP_RESOURCE_RETENTION_DAYS"))
	if err != nil || days < 1 || days > 3650 {
		days = 30
	}
	at := time.Now().UTC().AddDate(0, 0, days)
	return &at
}

func (h *Handler) appMountsForRecovery(ctx context.Context, appID uuid.UUID, slug string, owned bool) ([]model.AppStorageMount, error) {
	var apps []model.DeployedApp
	var versions []model.AppDeploymentVersion
	db := h.storage.DeployDB().WithContext(ctx)
	condition := " <> ?"
	if owned {
		condition = " = ?"
	}
	if err := db.Select("storage_mounts_json").Where("id"+condition, appID).Find(&apps).Error; err != nil {
		return nil, err
	}
	if err := db.Select("storage_mounts_json").Where("app_slug"+condition, slug).Find(&versions).Error; err != nil {
		return nil, err
	}
	var snapshots []string
	for _, app := range apps {
		snapshots = append(snapshots, app.StorageMountsJSON)
	}
	for _, version := range versions {
		snapshots = append(snapshots, version.StorageMountsJSON)
	}
	var mounts []model.AppStorageMount
	for _, snapshot := range snapshots {
		if snapshot == "" {
			continue
		}
		var stored []model.AppStorageMount
		if err := json.Unmarshal([]byte(snapshot), &stored); err != nil {
			return nil, errors.New("无法核对应用持久化存储归属")
		}
		mounts = append(mounts, stored...)
	}
	return mounts, nil
}

func storageMountUsesVolume(mount model.AppStorageMount, name string) bool {
	return mount.HostPath == "" && mount.VolumeName == name
}

func (h *Handler) previousManualPostgres(ctx context.Context, app model.DeployedApp) (*model.DeployResource, error) {
	var configs []model.AppConfigItem
	var ids []string
	if (app.AppConfigJSON != "" && json.Unmarshal([]byte(app.AppConfigJSON), &configs) != nil) ||
		(app.ResourceIDsJSON != "" && json.Unmarshal([]byte(app.ResourceIDsJSON), &ids) != nil) {
		return nil, errors.New("无法读取应用数据库配置")
	}
	return h.manualApplicationPostgresSource(ctx, app.Slug, configs, ids)
}

func (h *Handler) recordAppResourceRecovery(ctx context.Context, app model.DeployedApp, requestedBy, databaseAction string) ([]model.AppResourceRecovery, error) {
	if requestedBy == "" {
		requestedBy = app.CreatedBy
	}
	entry := func(kind, target, name string) model.AppResourceRecovery {
		return model.AppResourceRecovery{ID: uuid.New(), ApplicationID: app.ID, AppSlug: app.Slug, AppName: app.Name,
			RequestedBy: requestedBy, Kind: kind, Target: target, OriginalName: name, State: recoveryRetained}
	}
	db := h.storage.DeployDB().WithContext(ctx)
	if err := db.AutoMigrate(&model.AppResourceRecovery{}); err != nil {
		return nil, err
	}
	resources, err := h.storage.ListDeployResources(ctx, false)
	if err != nil {
		return nil, err
	}
	entries := []model.AppResourceRecovery{}
	for _, resource := range resources {
		if app.ID != uuid.Nil && resource.ApplicationID == app.ID.String() && resource.SourceResourceID != "" &&
			(resource.Type == "postgres" || resource.Type == "postgresql") {
			record := entry("postgres", resource.ID, resource.DatabaseName)
			record.ResourceID, record.SourceID = resource.ID, resource.SourceResourceID
			target, err := pgx.ParseConfig(resource.EnvVars["DATABASE_URL"])
			if err != nil || target.Database != resource.DatabaseName {
				return nil, errors.New("无法核对应用专属 PostgreSQL 连接配置")
			}
			record.Host, record.Port = target.Host, target.Port
			record.RecoveryName = "opc_recycle_" + strings.ReplaceAll(record.ID.String(), "-", "")
			if databaseAction == "recycle" {
				record.State = recoveryPending
			}
			entries = append(entries, record)
		} else if resource.ID == "db-"+app.Slug && resource.DatabaseName != "" {
			record := entry("legacy_database", resource.ID, resource.DatabaseName)
			record.ResourceID, record.SourceID = resource.ID, resource.SourceResourceID
			record.Host, record.Port = resource.Host, uint16(resource.Port)
			entries = append(entries, record)
		}
	}
	if !slices.ContainsFunc(entries, func(record model.AppResourceRecovery) bool { return record.Kind == "postgres" }) {
		source, err := h.previousManualPostgres(ctx, app)
		if err != nil {
			return nil, err
		}
		if source != nil {
			name := applicationPostgresName(app.Slug)
			dsn, err := postgresResourceURL(*source)
			if err != nil {
				return nil, err
			}
			config, err := pgx.ParseConfig(dsn.String())
			if err != nil {
				return nil, err
			}
			record := entry("postgres", "manual:"+source.ID, name)
			record.SourceID = source.ID
			record.Host, record.Port = config.Host, config.Port
			record.RecoveryName = "opc_recycle_" + strings.ReplaceAll(record.ID.String(), "-", "")
			if databaseAction == "recycle" {
				record.State = recoveryPending
			}
			entries = append(entries, record)
		}
	}
	mounts, err := h.appMountsForRecovery(ctx, app.ID, app.Slug, true)
	if err != nil {
		return nil, err
	}
	for _, mount := range mounts {
		switch mount.StorageBackend {
		case "", "docker-volume":
			if mount.HostPath == "" && strings.HasPrefix(mount.VolumeName, "opc-vol-"+app.Slug+"-") && volumeNameRegex.MatchString(mount.VolumeName) {
				record := entry("volume", mount.VolumeName, mount.VolumeName)
				record.NodeID = mount.StorageNodeID
				entries = append(entries, record)
			}
		case deploy.LocalDirectoryVolume:
		default:
			name := mount.StorageLocation
			if name == "" {
				name = mount.HostPath
			}
			if name == "" {
				name = mount.VolumeName
			}
			if name != "" {
				entries = append(entries, entry("storage_manual", name, name))
			}
		}
	}

	directories, err := h.applicationLocalDirectories(ctx, app.Slug)
	if err != nil {
		return nil, err
	}
	for _, directory := range directories {
		record := entry("local_directory", directory.nodeID+":"+path.Join(directory.root, directory.name), directory.name)
		record.NodeID, record.Root = directory.nodeID, directory.root
		entries = append(entries, record)
	}
	var resourceIDs []string
	if app.ResourceIDsJSON != "" && json.Unmarshal([]byte(app.ResourceIDsJSON), &resourceIDs) != nil {
		return nil, errors.New("无法读取应用资源绑定")
	}
	for _, resource := range resources {
		if resource.Type == objectStorageResourceType && slices.Contains(resourceIDs, resource.ID) {
			cfg, err := managedObjectResourceConfig(&resource)
			if err == nil {
				env := deploy.ApplicationBucketEnvironment(cfg, resource.ID, app.ID.String())
				record := entry("managed_bucket", resource.ID, env["S3_BUCKET"])
				record.ResourceID = resource.ID
				entries = append(entries, record)
			}
		}
	}
	if len(entries) > 0 {
		seen := make(map[string]bool, len(entries))
		unique := entries[:0]
		for _, record := range entries {
			key := record.Kind + "\x00" + record.Target
			if !seen[key] {
				seen[key] = true
				unique = append(unique, record)
			}
		}
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "application_id"}, {Name: "kind"}, {Name: "target"}},
			DoUpdates: clause.AssignmentColumns([]string{"state", "updated_at"}),
			Where: clause.Where{Exprs: []clause.Expression{clause.IN{
				Column: clause.Column{Table: "app_resource_recoveries", Name: "state"},
				Values: []interface{}{recoveryRetained, recoveryPending},
			}}},
		}).Create(&unique).Error; err != nil {
			return nil, err
		}
	}
	entries = nil
	err = db.Where("application_id = ?", app.ID).Order("created_at, id").Find(&entries).Error
	return entries, err
}

func (h *Handler) lockRecoveryPostgres(ctx context.Context, record model.AppResourceRecovery) (*pgx.Conn, error) {
	source, err := h.storage.GetDeployResourceByID(ctx, record.SourceID)
	if err != nil || (source.Type != "postgres" && source.Type != "postgresql") || !source.Enabled || source.SourceResourceID != "" {
		return nil, errors.New("原 PostgreSQL 实例资源不可用")
	}
	dsn, err := postgresResourceURL(*source)
	if err != nil {
		return nil, err
	}
	config, err := pgx.ParseConfig(dsn.String())
	if err != nil || !strings.EqualFold(config.Host, record.Host) || config.Port != record.Port {
		return nil, errors.New("原 PostgreSQL 实例地址已变化，请人工核对")
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, errors.New("无法连接原 PostgreSQL 实例")
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", record.OriginalName); err != nil {
		conn.Close(context.Background())
		return nil, errors.New("无法锁定应用 PostgreSQL 回收")
	}
	return conn, nil
}

func recoveryDatabaseIdentity(ctx context.Context, conn *pgx.Conn, name string) (uint32, string, error) {
	var oid uint32
	var marker string
	err := conn.QueryRow(ctx, "SELECT oid, COALESCE(shobj_description(oid, 'pg_database'), '') FROM pg_database WHERE datname = $1", name).Scan(&oid, &marker)
	return oid, marker, err
}

func renameRecoveryDatabase(ctx context.Context, conn *pgx.Conn, from, to string, allowConnections bool) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	oldName, newName := pgx.Identifier{from}.Sanitize(), pgx.Identifier{to}.Sanitize()
	if _, err := tx.Exec(ctx, "ALTER DATABASE "+oldName+" RENAME TO "+newName); err != nil {
		return errors.New("数据库无法改名，请检查现有会话、复制任务或名称占用后重试")
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("ALTER DATABASE %s ALLOW_CONNECTIONS %t", newName, allowConnections)); err != nil {
		return errors.New("无法更新数据库连接状态")
	}
	return tx.Commit(ctx)
}

func (h *Handler) postgresRecoveryHasReferences(ctx context.Context, record model.AppResourceRecovery) (bool, error) {
	type configSnapshot struct {
		ResourceIDsJSON string
		AppConfigJSON   string
	}
	db := h.storage.DeployDB().WithContext(ctx)
	var current, versions []configSnapshot
	if err := db.Model(&model.DeployedApp{}).Select("resource_ids_json", "app_config_json").
		Where("id <> ?", record.ApplicationID).Find(&current).Error; err != nil {
		return false, err
	}
	others := db.Model(&model.DeployedApp{}).Select("slug").Where("id <> ?", record.ApplicationID)
	if err := db.Model(&model.AppDeploymentVersion{}).Select("resource_ids_json", "app_config_json").
		Where("app_slug IN (?) AND (is_active = ? OR status = ?)", others, true, model.AppStatusBuilding).
		Find(&versions).Error; err != nil {
		return false, err
	}
	for _, snapshot := range append(current, versions...) {
		var ids []string
		var configs []model.AppConfigItem
		if (snapshot.ResourceIDsJSON != "" && json.Unmarshal([]byte(snapshot.ResourceIDsJSON), &ids) != nil) ||
			(snapshot.AppConfigJSON != "" && json.Unmarshal([]byte(snapshot.AppConfigJSON), &configs) != nil) {
			return false, errors.New("无法核对其他应用的数据库绑定")
		}
		if record.ResourceID != "" && slices.Contains(ids, record.ResourceID) {
			return true, nil
		}
		for _, item := range configs {
			if record.ResourceID != "" && item.ResourceID == record.ResourceID {
				return true, nil
			}
			for _, name := range []string{record.OriginalName, record.RecoveryName} {
				if name != "" && (item.Value == name || strings.Contains(item.Value, "/"+name+"?") || strings.HasSuffix(item.Value, "/"+name)) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func (h *Handler) quarantineAppResource(ctx context.Context, record *model.AppResourceRecovery) error {
	db := h.storage.DeployDB().WithContext(ctx)
	updates := map[string]any{"state": recoveryQuarantined, "available_at": recoveryAvailableAt()}
	switch record.Kind {
	case "postgres":
		referenced, err := h.postgresRecoveryHasReferences(ctx, *record)
		if err != nil {
			return err
		}
		if referenced {
			return errors.New("其他应用仍引用该数据库，请先核对依赖")
		}
		conn, err := h.lockRecoveryPostgres(ctx, *record)
		if err != nil {
			return err
		}
		defer conn.Close(context.Background())
		marker := "opc:application:" + record.ApplicationID.String()
		oid, stored, err := recoveryDatabaseIdentity(ctx, conn, record.RecoveryName)
		if errors.Is(err, pgx.ErrNoRows) {
			oid, stored, err = recoveryDatabaseIdentity(ctx, conn, record.OriginalName)
			if errors.Is(err, pgx.ErrNoRows) {
				return db.Model(record).Update("state", recoveryPurged).Error
			}
			if err != nil || stored != marker || (record.DatabaseOID != 0 && record.DatabaseOID != oid) {
				return errors.New("数据库归属无法核实，请保留并由管理员核对")
			}
			if err := db.Model(record).Updates(map[string]any{"database_oid": oid, "state": recoveryPending}).Error; err != nil {
				return err
			}
			if err := renameRecoveryDatabase(ctx, conn, record.OriginalName, record.RecoveryName, false); err != nil {
				return err
			}
		} else if err != nil || stored != marker || record.DatabaseOID != oid {
			return errors.New("回收库的归属无法核实")
		}
	case "volume", "local_directory":
		mounts, err := h.appMountsForRecovery(ctx, record.ApplicationID, record.AppSlug, false)
		if err != nil {
			return err
		}
		for _, mount := range mounts {
			if (record.Kind == "volume" && storageMountUsesVolume(mount, record.OriginalName)) ||
				(record.Kind == "local_directory" && mount.StorageNodeID == record.NodeID && path.Dir(mount.HostPath) == path.Join(record.Root, record.OriginalName)) {
				return errors.New("其他应用仍引用该存储，请先核对依赖")
			}
		}
		if record.Kind == "volume" {
			if h.usesRemoteStorage() {
				return errors.New("请在卷所在 Swarm 节点核对后处理")
			}
			volumes, err := h.getStorageInspector().QueryDockerVolumesRaw(ctx)
			if err != nil {
				return err
			}
			found := slices.IndexFunc(volumes, func(v *deploy.DockerVolumeDF) bool {
				return v != nil && v.Name == record.OriginalName && v.CreatedAt != ""
			})
			if found < 0 || volumes[found].UsageData.RefCount != 0 {
				return errors.New("Docker 卷的身份或引用状态无法确认")
			}
			updates["volume_created_at"] = volumes[found].CreatedAt
		}
	default:
		return errors.New("该资源需要人工核对归属")
	}
	return db.Model(record).Updates(updates).Error
}

func (h *Handler) AdminListAppResourceRecovery(c *gin.Context) {
	var records []model.AppResourceRecovery
	db := h.storage.DeployDB().WithContext(c.Request.Context())
	var ready int64
	active := db.Model(&model.AppResourceRecovery{}).Where("state <> ?", recoveryPurged)
	if err := active.Session(&gorm.Session{}).Where("state = ? AND available_at <= ?", recoveryQuarantined, time.Now().UTC()).Count(&ready).Error; err != nil {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RECOVERY_UNAVAILABLE", "无法读取应用资源回收记录")
		return
	}
	if err := active.Order("available_at, created_at desc").Limit(500).Find(&records).Error; err != nil {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RECOVERY_UNAVAILABLE", "无法读取应用资源回收记录")
		return
	}
	c.JSON(http.StatusOK, gin.H{"resources": records, "ready_count": ready, "volume_recycle_supported": !h.usesRemoteStorage()})
}

func (h *Handler) AdminUpdateAppResourceRecovery(c *gin.Context) {
	var req struct {
		Action  string `json:"action"`
		Confirm string `json:"confirm"`
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil || c.ShouldBindJSON(&req) != nil {
		writeErrorEnvelope(c, http.StatusBadRequest, "APP_RECOVERY_INVALID", "无效回收操作")
		return
	}
	ctx := c.Request.Context()
	db := h.storage.DeployDB().WithContext(ctx)
	var record model.AppResourceRecovery
	if err := db.First(&record, "id = ?", id).Error; err != nil {
		writeErrorEnvelope(c, http.StatusNotFound, "APP_RECOVERY_NOT_FOUND", "未找到回收记录")
		return
	}
	if !h.tryLockDeploySlug(record.AppSlug) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_BUSY", "应用正在执行部署或管理操作")
		return
	}
	defer h.unlockDeploySlug(record.AppSlug)
	if err := db.First(&record, "id = ?", id).Error; err != nil {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RECOVERY_UNAVAILABLE", "无法读取回收记录")
		return
	}
	var count int64
	if err := db.Model(&model.DeployedApp{}).Where("id = ?", record.ApplicationID).Count(&count).Error; err != nil || count != 0 {
		writeErrorEnvelope(c, http.StatusConflict, "APP_RECOVERY_ACTIVE", "原应用尚未完成下线")
		return
	}
	switch req.Action {
	case "recycle":
		if record.State != recoveryRetained && record.State != recoveryPending {
			err = errors.New("该资源不能重复移入回收站")
		} else {
			err = h.quarantineAppResource(ctx, &record)
		}
	case "restore", "purge":
		err = h.finishAppResourceRecovery(ctx, &record, req.Action, req.Confirm)
	default:
		err = errors.New("无效回收操作")
	}
	if err != nil {
		writeErrorEnvelope(c, http.StatusConflict, "APP_RECOVERY_BLOCKED", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0})
}

func (h *Handler) finishAppResourceRecovery(ctx context.Context, record *model.AppResourceRecovery, action, confirm string) error {
	db := h.storage.DeployDB().WithContext(ctx)
	name := record.OriginalName
	if record.RecoveryName != "" {
		name = record.RecoveryName
	}
	if record.State != recoveryQuarantined || confirm != name {
		return errors.New("请核对回收资源并输入完整名称")
	}
	if action == "purge" && (record.AvailableAt == nil || time.Now().Before(*record.AvailableAt)) {
		return errors.New("资源仍处于保留期")
	}
	state := recoveryPurged
	if action == "restore" {
		state = recoveryRetained
	}
	switch record.Kind {
	case "postgres":
		if err := h.finishPostgresRecovery(ctx, record, action); err != nil {
			return err
		}
	case "volume", "local_directory":
		if action == "purge" {
			if err := h.removeRecoveryStorage(ctx, *record, false); err != nil {
				return err
			}
		}
	default:
		return errors.New("该资源需要人工核对归属")
	}
	return db.Model(record).Update("state", state).Error
}

func (h *Handler) finishPostgresRecovery(ctx context.Context, record *model.AppResourceRecovery, action string) error {
	conn, err := h.lockRecoveryPostgres(ctx, *record)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	oid, marker, err := recoveryDatabaseIdentity(ctx, conn, record.RecoveryName)
	if errors.Is(err, pgx.ErrNoRows) {
		if action == "purge" {
			return nil
		}
		restoredOID, restoredMarker, restoreErr := recoveryDatabaseIdentity(ctx, conn, record.OriginalName)
		if restoreErr == nil && restoredOID == record.DatabaseOID && restoredMarker == "opc:application:"+record.ApplicationID.String() {
			return nil
		}
	}
	if err != nil || oid != record.DatabaseOID || marker != "opc:application:"+record.ApplicationID.String() {
		return errors.New("回收库的归属无法核实")
	}
	if action == "purge" {
		dependency := *record
		dependency.OriginalName = ""
		referenced, err := h.postgresRecoveryHasReferences(ctx, dependency)
		if err != nil {
			return err
		}
		if referenced {
			return errors.New("回收库仍被其他应用引用")
		}
		if _, err := conn.Exec(ctx, "DROP DATABASE "+pgx.Identifier{record.RecoveryName}.Sanitize()); err != nil {
			return errors.New("数据库清除失败，请核对现有连接与复制任务")
		}
		return nil
	}
	var count int64
	if err := h.storage.DeployDB().WithContext(ctx).Model(&model.DeployedApp{}).Where("slug = ?", record.AppSlug).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return errors.New("该标识已有新应用，请使用备份或由管理员将旧库恢复到其他名称")
	}
	return renameRecoveryDatabase(ctx, conn, record.RecoveryName, record.OriginalName, true)
}

func (h *Handler) removeRecoveryStorage(ctx context.Context, record model.AppResourceRecovery, duringAppDelete bool) error {
	appID, slug := uuid.Nil, ""
	if duringAppDelete {
		appID, slug = record.ApplicationID, record.AppSlug
	}
	mounts, err := h.appMountsForRecovery(ctx, appID, slug, false)
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if (record.Kind == "volume" && storageMountUsesVolume(mount, record.OriginalName)) ||
			(record.Kind == "local_directory" && mount.StorageNodeID == record.NodeID && path.Dir(mount.HostPath) == path.Join(record.Root, record.OriginalName)) {
			return errors.New("存储仍被应用或版本引用")
		}
	}
	if record.Kind == "local_directory" {
		if h.caproverClient == nil || !directoryRoot.MatchString(record.Root) || !swarmStorageNodeID.MatchString(record.NodeID) ||
			record.OriginalName != record.AppSlug+"-"+record.ApplicationID.String() {
			return errors.New("无法核对本地目录归属")
		}
		return h.caproverClient.RemoveLocalApplicationDirectory(ctx, record.NodeID, record.Root, record.OriginalName)
	}
	if h.usesRemoteStorage() {
		return errors.New("请在卷所在 Swarm 节点核对后处理")
	}
	inspector := h.getStorageInspector()
	volumes, err := inspector.QueryDockerVolumesRaw(ctx)
	if err != nil {
		return err
	}
	for _, volume := range volumes {
		if volume == nil || volume.Name != record.OriginalName {
			continue
		}
		if volume.UsageData.RefCount != 0 || (!duringAppDelete && record.VolumeCreatedAt == "") ||
			(record.VolumeCreatedAt != "" && volume.CreatedAt != record.VolumeCreatedAt) {
			return errors.New("卷的身份或引用状态已变化，请重新核对")
		}
		return inspector.RemoveDockerVolume(ctx, record.OriginalName, false)
	}
	return nil
}

func (h *Handler) purgeAppStorage(ctx context.Context, records []model.AppResourceRecovery) error {
	for _, record := range records {
		if (record.Kind != "volume" && record.Kind != "local_directory") || record.State == recoveryPurged {
			continue
		}
		if err := h.removeRecoveryStorage(ctx, record, true); err != nil {
			return err
		}
		if err := h.storage.DeployDB().WithContext(ctx).Model(&record).
			Updates(map[string]any{"state": recoveryPurged, "available_at": nil}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) quarantinePendingAppResources(ctx context.Context, records []model.AppResourceRecovery, databaseAction string) []string {
	if databaseAction != "recycle" {
		return nil
	}
	var warnings []string
	for _, record := range records {
		if record.Kind != "postgres" || record.State != recoveryPending {
			continue
		}
		if err := h.quarantineAppResource(ctx, &record); err != nil {
			warnings = append(warnings, record.OriginalName+"："+err.Error())
		}
	}
	return warnings
}

func (h *Handler) protectedRecoveryVolumes(ctx context.Context) ([]model.AppResourceRecovery, error) {
	db := h.storage.DeployDB().WithContext(ctx)
	if !db.Migrator().HasTable(&model.AppResourceRecovery{}) {
		if db.Dialector.Name() == "sqlite" {
			return nil, nil
		}
		return nil, errors.New("应用资源回收登记不可用")
	}
	var records []model.AppResourceRecovery
	err := db.Select("application_id", "original_name").Where("kind = ? AND state <> ?", "volume", recoveryPurged).Find(&records).Error
	return records, err
}

func (h *Handler) checkRecoveryVolumeReservations(ctx context.Context, appID uuid.UUID, mounts []model.AppStorageMount) error {
	if len(mounts) == 0 {
		return nil
	}
	records, err := h.protectedRecoveryVolumes(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.ApplicationID == appID {
			continue
		}
		if slices.ContainsFunc(mounts, func(m model.AppStorageMount) bool { return storageMountUsesVolume(m, record.OriginalName) }) {
			return fmt.Errorf("持久卷 %s 仍由已删除应用保留，请选择新的存储", record.OriginalName)
		}
	}
	return nil
}
