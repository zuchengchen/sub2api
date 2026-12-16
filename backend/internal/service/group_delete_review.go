package service

import (
	"context"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// GroupDeleteImpact deliberately exposes no key material or identifiers of members.
type GroupDeleteImpact struct {
	GroupID                 int64  `json:"group_id"`
	GroupName               string `json:"group_name"`
	UserCount               int    `json:"user_count"`
	KeyCount                int    `json:"key_count"`
	ActiveSubscriptionCount int    `json:"active_subscription_count"`
	ImpactToken             string `json:"impact_token"`
}

type GroupDeleteConfirmation struct {
	Confirm     bool   `json:"confirm"`
	GroupID     int64  `json:"group_id"`
	ImpactToken string `json:"impact_token"`
}

var (
	ErrGroupDeleteConfirmationRequired = infraerrors.Conflict("GROUP_DELETE_CONFIRMATION_REQUIRED", "Review the affected users, keys and subscriptions before deleting this group")
	ErrGroupDeleteImpactChanged        = infraerrors.Conflict("GROUP_DELETE_IMPACT_CHANGED", "Group or affected members changed. Review the current impact and confirm again")
)

func (impact GroupDeleteImpact) Validate(confirmation *GroupDeleteConfirmation) error {
	if confirmation == nil {
		if impact.KeyCount > 0 || impact.ActiveSubscriptionCount > 0 {
			return ErrGroupDeleteConfirmationRequired
		}
		return nil
	}
	if !confirmation.Confirm || confirmation.GroupID != impact.GroupID || impact.ImpactToken == "" || confirmation.ImpactToken != impact.ImpactToken {
		return ErrGroupDeleteImpactChanged
	}
	return nil
}

// Cache invalidation uses the membership locked in the deletion transaction.
type GroupDeletion struct {
	Impact            GroupDeleteImpact
	Keys              []string `json:"-"`
	SubscriptionUsers []int64  `json:"-"`
}

type GroupDeleteReviewRepository interface {
	GroupDeleteImpact(context.Context, int64) (*GroupDeleteImpact, error)
	DeleteCascadeReviewed(context.Context, int64, bool, *GroupDeleteConfirmation) (*GroupDeletion, error)
}

func (s *adminServiceImpl) GetGroupDeleteImpact(ctx context.Context, id int64) (*GroupDeleteImpact, error) {
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple {
		if _, err := s.GetGroup(ctx, id); err != nil {
			return nil, err
		}
	}
	repo, ok := s.groupRepo.(GroupDeleteReviewRepository)
	if !ok {
		return nil, fmt.Errorf("group deletion review unavailable")
	}
	return repo.GroupDeleteImpact(ctx, id)
}

func (s *adminServiceImpl) DeleteGroupReviewed(ctx context.Context, id int64, requireEmpty bool, confirmation *GroupDeleteConfirmation) (*GroupDeleteImpact, error) {
	repo, ok := s.groupRepo.(GroupDeleteReviewRepository)
	if !ok {
		return nil, fmt.Errorf("group deletion review unavailable")
	}
	requireEmpty = requireEmpty || (s.cfg != nil && s.cfg.RunMode == config.RunModeSimple)
	result, err := repo.DeleteCascadeReviewed(ctx, id, requireEmpty, confirmation)
	if err != nil {
		if result != nil {
			return &result.Impact, err
		}
		return nil, err
	}
	s.invalidateDeletedGroup(ctx, id, result.SubscriptionUsers, result.Keys)
	return &result.Impact, nil
}
