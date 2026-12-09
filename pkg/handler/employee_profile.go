package handler

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/accountcenter"
	"weknora-tokendance/pkg/identity"
	"weknora-tokendance/pkg/kbridge"
	"weknora-tokendance/pkg/model"
	"weknora-tokendance/pkg/syncer"
	"weknora-tokendance/pkg/wecom"

	"github.com/golang-jwt/jwt/v5"
)

type employeeProfile struct {
	wecomID          string
	email            string
	name             string
	deptCode         string
	deptName         string
	hasAccountCenter bool
	userMobile       string
	userSysNo        string
	userName         string
	employeeID       string
	userEmail        string
}

func (p employeeProfile) claims() jwt.MapClaims {
	claims := jwt.MapClaims{
		"wecom_id":  p.wecomID,
		"email":     p.email,
		"name":      p.name,
		"dept_code": p.deptCode,
		"dept_name": p.deptName,
	}
	if p.hasAccountCenter {
		claims["user_mobile"] = p.userMobile
		claims["user_sysno"] = p.userSysNo
		claims["user_name"] = p.userName
		claims["employee_id"] = p.employeeID
		claims["user_email"] = p.userEmail
	}
	return claims
}

func employeeProfileFromAccountCenter(user *accountcenter.SysUser) employeeProfile {
	profile := employeeProfileFromWeCom(&wecom.UserDetail{UserID: user.UnionNo, Name: user.UserName, Email: user.Email})
	profile.hasAccountCenter = true
	profile.userMobile = strings.TrimSpace(user.Mobile)
	profile.userSysNo = strings.TrimSpace(user.UserNo)
	profile.userName = strings.TrimSpace(user.UserName)
	profile.employeeID = strings.TrimSpace(user.EmployeeID)
	profile.userEmail = strings.TrimSpace(user.Email)
	return profile
}

func employeeProfileFromWeCom(detail *wecom.UserDetail) employeeProfile {
	email := strings.TrimSpace(detail.BizMail)
	if email == "" {
		email = strings.TrimSpace(detail.Email)
	}
	name := detail.Name
	if strings.TrimSpace(name) == "" {
		name = detail.UserID
	}
	return employeeProfile{wecomID: detail.UserID, email: email, name: name}
}

func employeeProfileFromKnowledge(user *model.WeKnoraUser) employeeProfile {
	if user == nil {
		return employeeProfile{}
	}
	var preferences struct {
		WeComID string `json:"wecom_userid"`
	}
	if err := json.Unmarshal([]byte(user.Preferences), &preferences); err != nil {
		preferences.WeComID = ""
	}
	return employeeProfile{wecomID: strings.TrimSpace(preferences.WeComID), email: user.Email, name: user.Username}
}

type employeeDepartmentDirectory interface {
	GetDepartmentByCode(ctx context.Context, code string) (*accountcenter.SysDepartment, error)
}

func (p *employeeProfile) resolveDepartment(ctx context.Context, cfg *config.Config, directory employeeDepartmentDirectory, departments *syncer.Syncer, account *accountcenter.SysUser, knowledgeUser *model.WeKnoraUser) bool {
	var targetDept, directDept *accountcenter.SysDepartment
	if account != nil && account.DepartmentCode != "" {
		if departments != nil {
			targetDept, _ = departments.FindTargetDepartmentForUser(ctx, account.DepartmentCode)
		}
		if directory != nil {
			directDept, _ = directory.GetDepartmentByCode(ctx, account.DepartmentCode)
		}
		if targetDept == nil && directDept != nil {
			targetDept = directDept
			for targetDept.DepartmentLevel != 1 && targetDept.ParentCode != "" && targetDept.ParentCode != "1000000000000000000" {
				parent, err := directory.GetDepartmentByCode(ctx, targetDept.ParentCode)
				if err != nil || parent == nil || parent.DepartmentCode == targetDept.DepartmentCode {
					break
				}
				targetDept = parent
			}
		}
	}

	switch {
	case targetDept != nil:
		p.deptCode, p.deptName = targetDept.DepartmentCode, targetDept.DepartmentName
	case account != nil:
		p.deptCode, p.deptName = account.DepartmentCode, account.DepartmentCode
	case cfg != nil && cfg.GraphQL.UsesNativeWeCom() && knowledgeUser != nil && knowledgeUser.TenantID == 10001:
		p.deptCode, p.deptName = "10001", "公共工作区"
		return slices.Contains(cfg.Code.DefaultWorkspaceAdminUserIDs, p.wecomID)
	}
	return account != nil && account.ThirdUserID != "" &&
		((targetDept != nil && targetDept.ThirdManagerID == account.ThirdUserID) ||
			(directDept != nil && directDept.ThirdManagerID == account.ThirdUserID))
}

func (h *IntegrationHandler) resolveWorkEmployeeProfile(ctx context.Context, link *model.IdentityLink) employeeProfile {
	user, _ := kbridge.NewWeKnoraStore(h.storage).GetUserByID(ctx, link.KnowledgeUserID)
	profile := employeeProfileFromKnowledge(user)
	if h.cfg.GraphQL.UsesNativeWeCom() {
		if id, ok := strings.CutPrefix(link.ImmutableSubject, link.OrganizationID+":"); ok && link.IdentitySource == identity.SourceNativeWeCom {
			profile.wecomID = id
		}
		profile.resolveDepartment(ctx, h.cfg, nil, nil, nil, user)
		return profile
	}
	if h.ac == nil || profile.wecomID == "" {
		return profile
	}

	directoryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	account, err := h.ac.GetUserByUnionNo(directoryCtx, profile.wecomID)
	if err != nil || account == nil || account.ID != link.ImmutableSubject {
		return profile
	}

	resolved := employeeProfileFromAccountCenter(account)
	if resolved.email == "" {
		resolved.email = profile.email
	}
	resolved.resolveDepartment(directoryCtx, h.cfg, h.ac, h.syncer, account, nil)
	return resolved
}
