package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"weknora-tokendance/pkg/deploy"
	"weknora-tokendance/pkg/model"
)

func describeSwarmMounts(snapshot deploy.SwarmStorage, slug string, mounts []model.AppStorageMount, appStatus string) []model.AppStorageMountDetail {
	attached := make(map[string]deploy.SwarmMount)
	running := false
	for _, service := range snapshot.Services {
		if service.Name == slug || service.Name == "srv-captain--"+slug {
			for _, m := range service.Mounts {
				attached[m.Target] = m
			}
			running = service.RunningTasks > 0
			break
		}
	}
	sizes := make(map[string]int64, len(snapshot.Volumes))
	for _, volume := range snapshot.Volumes {
		sizes[volume.Name] = volume.SizeBytes
	}
	details := make([]model.AppStorageMountDetail, 0, len(mounts))
	for _, m := range mounts {
		detail := model.AppStorageMountDetail{AppStorageMount: m, Status: "missing", SizeHuman: "未知", SeedProtected: m.SeedFilesCount > 0}
		if live, ok := attached[m.ContainerPath]; ok {
			if (m.HostPath == "" && live.Type == "volume" && live.Source == m.VolumeName) ||
				(live.Type == "bind" && live.Source == m.HostPath) {
				detail.Status = "pending"
				switch appStatus {
				case model.AppStatusFailed, model.AppStatusCancelled, model.AppStatusRunning, "unhealthy":
					if !running {
						detail.Status = "stopped"
					}
				}
				sz, present := sizes[live.Source]
				if running && (live.Type == "bind" || present) {
					detail.Status = "mounted"
				}
				if live.Type == "volume" && present && sz >= 0 {
					detail.SizeBytes = sz
					detail.SizeHuman = deploy.FormatBytes(uint64(sz))
				}
			} else {
				detail.Status = "mismatch"
			}
		}
		details = append(details, detail)
	}
	return details
}

func (h *Handler) verifyAllocatedVolumes(ctx context.Context, slug string, mounts []model.AppStorageMount) error {
	var allocated []model.AppStorageMount
	var binds []model.AppStorageMount
	for _, mount := range mounts {
		if deploy.IsDirectoryVolume(mount.StorageBackend) {
			binds = append(binds, mount)
		} else if mount.ResourceID != "" {
			allocated = append(allocated, mount)
		}
	}
	if len(binds) > 0 {
		if err := h.verifyRunningBinds(ctx, slug, binds); err != nil {
			return err
		}
	}
	if len(allocated) == 0 {
		return nil
	}
	snapshot, err := h.caproverClient.ApplicationStorage(ctx)
	if err != nil {
		return fmt.Errorf("verify Swarm application mounts: %w", err)
	}
	for _, detail := range describeSwarmMounts(snapshot, slug, allocated, "") {
		if detail.Status != "mounted" || snapshot.Disk.Nodes[0].NodeID != detail.StorageNodeID {
			return fmt.Errorf("Swarm did not mount the assigned volume at %s", detail.ContainerPath)
		}
	}
	return nil
}

func (h *Handler) verifyRunningBinds(ctx context.Context, slug string, mounts []model.AppStorageMount) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		probeCtx, stopProbe := context.WithTimeout(ctx, 8*time.Second)
		tasks, err := h.caproverClient.RunningApplicationBinds(probeCtx, slug)
		stopProbe()
		if err == nil && len(tasks) == 1 && !slices.ContainsFunc(mounts, func(mount model.AppStorageMount) bool {
			return tasks[0].NodeID != mount.StorageNodeID || !slices.ContainsFunc(tasks[0].Mounts, func(actual deploy.SwarmMount) bool {
				return actual.Source == mount.HostPath && actual.Target == mount.ContainerPath
			})
		}) {
			return nil
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return fmt.Errorf("无法查询容器挂载状态：%w", err)
			}
			return fmt.Errorf("容器未挂载分配的存储路径：%w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (h *Handler) adminGetSwarmStorage(c *gin.Context) {
	ctx := c.Request.Context()
	snapshot, err := h.caproverClient.ApplicationStorage(ctx)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Swarm 存储信息不可用，请检查 Deploy 版本和管理连接"})
		return
	}
	h.syncLocalDirectoryVolumeRoots(ctx, snapshot.VolumeRoots)
	apps, err := h.storage.ListApps(ctx)
	if err != nil {
		c.JSON(500, gin.H{"error": "无法读取应用存储绑定"})
		return
	}
	node := snapshot.Disk.Nodes[0]
	disk := node.Disks[0]
	volumeRoots := make([]model.DeployVolumeRoot, 0, len(snapshot.VolumeRoots))
	for _, item := range snapshot.VolumeRoots {
		vr := model.DeployVolumeRoot{
			Root:           item.Root,
			NodeID:         item.NodeID,
			Backend:        item.Backend,
			FilesystemType: item.FilesystemType,
			Writable:       item.Writable,
			Available:      item.Available,
			Error:          item.Error,
		}
		if item.TotalBytes > 0 {
			vr.TotalBytes = item.TotalBytes
			vr.UsedBytes = item.UsedBytes
			vr.FreeBytes = item.FreeBytes
			vr.TotalHuman = deploy.FormatBytes(item.TotalBytes)
			vr.UsedHuman = deploy.FormatBytes(item.UsedBytes)
			vr.FreeHuman = deploy.FormatBytes(item.FreeBytes)
			vr.UsageRatio = item.UsageRatio
			if vr.UsageRatio == 0 && item.UsedBytes > 0 {
				vr.UsageRatio = math.Round(float64(item.UsedBytes)*1000/float64(item.TotalBytes)) / 10
			}
		}
		volumeRoots = append(volumeRoots, vr)
	}
	summary := model.GlobalStorageSummary{
		Source: "swarm", NodeID: node.NodeID, NodeName: node.Hostname,
		ServerDisk: model.StorageServerDiskInfo{
			Path: "Deploy 数据目录所在文件系统", TotalBytes: disk.Total, UsedBytes: disk.Used, FreeBytes: disk.Available,
			TotalHuman: deploy.FormatBytes(disk.Total), UsedHuman: deploy.FormatBytes(disk.Used), FreeHuman: deploy.FormatBytes(disk.Available),
			UsageRatio: math.Round(float64(disk.Used)*1000/float64(disk.Total)) / 10, IsLowSpace: disk.Severity != "normal",
		},
		VolumeRoots: volumeRoots,
		AppsStorage: make([]model.AppStorageOverview, 0, len(apps)),
	}
	refs, err := h.referencedAppVolumes(ctx)
	if err != nil {
		c.JSON(500, gin.H{"error": "无法校验应用和历史版本的卷引用"})
		return
	}
	for _, service := range snapshot.Services {
		for _, mount := range service.Mounts {
			if mount.Type == "volume" {
				refs[mount.Source] = true
			}
		}
	}
	objectResources, err := h.managedObjectResources(ctx)
	if err != nil {
		c.JSON(500, gin.H{"error": "无法读取对象存储绑定"})
		return
	}
	for _, app := range apps {
		var mounts []model.AppStorageMount
		if app.StorageMountsJSON != "" && json.Unmarshal([]byte(app.StorageMountsJSON), &mounts) != nil {
			c.JSON(500, gin.H{"error": "应用的卷配置无效"})
			return
		}
		object := appObjectStorage(app, objectResources)
		if len(mounts) == 0 && object == nil {
			continue
		}
		details := describeSwarmMounts(snapshot, app.Slug, mounts, app.Status)
		storage := model.AppStorageOverview{ObjectStorage: object, AppSlug: app.Slug, AppName: app.Name, AppStatus: app.Status, Mounts: details, MountsCount: len(details)}
		for _, item := range details {
			if item.Status == "mounted" {
				summary.TotalVolumes++
			}
			storage.TotalBytes += item.SizeBytes
		}
		storage.TotalHuman = deploy.FormatBytes(uint64(storage.TotalBytes))
		summary.TotalBytes += storage.TotalBytes
		summary.AppsStorage = append(summary.AppsStorage, storage)
	}
	for _, vol := range snapshot.Volumes {
		if !strings.HasPrefix(vol.Name, "opc-vol-") || refs[vol.Name] || vol.RefCount != 0 {
			continue
		}
		size := max(0, vol.SizeBytes)
		human := "未知"
		if vol.SizeBytes >= 0 {
			human = deploy.FormatBytes(uint64(size))
		}
		summary.OrphanVolumes = append(summary.OrphanVolumes, model.OrphanVolumeInfo{VolumeName: vol.Name, Driver: vol.Driver, SizeBytes: size, SizeHuman: human})
		summary.OrphanTotalBytes += size
	}
	summary.TotalHuman = deploy.FormatBytes(uint64(summary.TotalBytes))
	summary.OrphanVolumesCount = len(summary.OrphanVolumes)
	summary.OrphanTotalHuman = deploy.FormatBytes(uint64(summary.OrphanTotalBytes))
	c.JSON(http.StatusOK, summary)
}
