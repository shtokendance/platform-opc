package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/identity"
	"weknora-tokendance/pkg/model"
	"weknora-tokendance/pkg/storage"
	"weknora-tokendance/pkg/wecom"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	errWeComDirectoryUnavailable = errors.New("wecom directory unavailable")
	wecomMobilePattern           = regexp.MustCompile(`^[0-9]{6,20}$`)
)

type wecomProfileAPI interface {
	GetUserDetailByID(userID string) (*wecom.UserDetail, error)
}

// resolveNativeWeComAccount binds the authenticated enterprise subject to one
// exact local account. An email match alone cannot attach an existing account.
func resolveNativeWeComAccount(ctx context.Context, cfg *config.Config, directory wecomProfileAPI, s *storage.Storage, userID string) (*model.WeKnoraUser, *model.IdentityLink, error) {
	org := strings.TrimSpace(cfg.WeCom.CorpID)
	if org == "" || userID == "" {
		return nil, nil, identity.ErrNotProvisioned
	}
	if directory == nil {
		return nil, nil, errWeComDirectoryUnavailable
	}
	profile, err := directory.GetUserDetailByID(userID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", errWeComDirectoryUnavailable, err)
	}
	if profile == nil || profile.UserID != userID || profile.Status != 1 {
		return nil, nil, identity.ErrNotProvisioned
	}

	subject := org + ":" + userID
	existing, err := s.FindIdentityLinkBySubject(ctx, identity.SourceNativeWeCom, org, subject)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, err
	}
	if existing == nil {
		if err := provisionNativeWeComAccount(ctx, cfg, s, org, subject, profile); err != nil {
			return nil, nil, err
		}
	}

	link, err := identity.NewService(s).Resolve(ctx, identity.SourceNativeWeCom, org, subject)
	if err != nil {
		return nil, nil, err
	}
	var user model.WeKnoraUser
	if err := s.DB().WithContext(ctx).First(&user, "id = ? AND is_active = ?", link.KnowledgeUserID, true).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, identity.ErrNotProvisioned
		}
		return nil, nil, err
	}
	return &user, link, nil
}

func provisionNativeWeComAccount(ctx context.Context, cfg *config.Config, s *storage.Storage, org, subject string, profile *wecom.UserDetail) error {
	var email string
	for _, raw := range []string{profile.BizMail, profile.Email} {
		candidate := strings.TrimSpace(raw)
		if parsed, err := mail.ParseAddress(candidate); err == nil && parsed.Address == candidate {
			email = strings.ToLower(candidate)
			break
		}
	}
	// Keep the existing phone-based address when a suffix is configured.
	phone := strings.TrimPrefix(strings.TrimSpace(profile.Mobile), "+")
	if email == "" && cfg.Sync.FallbackEmailDomain != "" && wecomMobilePattern.MatchString(phone) {
		email = phone + "@" + cfg.Sync.FallbackEmailDomain
	}

	// Both writes are safe to retry across the separate databases. A primary
	// key derived from the enterprise subject lets a later login complete a
	// partially provisioned account without matching on email or user name.
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity.SourceNativeWeCom+":"+subject)).String()
	if email == "" {
		// Knowledge OIDC requires an email lookup key. New WeCom apps can
		// receive no contact fields, so use a non-deliverable address tied to
		// the same enterprise subject as the local account.
		email = id + "@wecom.invalid"
	}
	name := strings.Join(strings.Fields(profile.Name), " ")
	if name == "" {
		name = "wecom"
	}
	runes := []rune(name)
	if len(runes) > 60 {
		name = string(runes[:60])
	}
	prefs, err := json.Marshal(map[string]interface{}{"wecom_userid": profile.UserID, "oidc_only_login": true})
	if err != nil {
		return err
	}
	user := model.WeKnoraUser{
		ID: id, Username: name + "-" + id[:12], Email: email,
		PasswordHash: "!", IsActive: true, Preferences: string(prefs),
		TenantID: cfg.WeKnora.RootTenantID,
	}
	db := s.DB().WithContext(ctx)
	if res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&user); res.Error != nil {
		return res.Error
	} else if res.RowsAffected == 0 {
		if err := db.First(&user, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return identity.ErrConflict
			}
			return err
		}
		if !user.IsActive {
			return identity.ErrNotProvisioned
		}
	}
	if cfg.WeKnora.RootTenantID > 0 {
		if err := s.EnsureTenantMembership(ctx, id, cfg.WeKnora.RootTenantID, "contributor"); err != nil {
			return err
		}
	}
	link := &model.IdentityLink{
		IdentitySource: identity.SourceNativeWeCom, OrganizationID: org,
		ImmutableSubject: subject, KnowledgeUserID: id, Status: "active",
	}
	if err := s.InsertIdentityLink(ctx, link); err != nil {
		// If another login inserted the same subject first, the normal
		// resolution path will verify its status and ownership.
		if _, lookupErr := s.FindIdentityLinkBySubject(ctx, identity.SourceNativeWeCom, org, subject); lookupErr != nil {
			return err
		}
	}
	return nil
}
