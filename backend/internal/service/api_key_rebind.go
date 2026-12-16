package service

import "context"

// KeyRebindTarget is the server-side input to the user-facing preview. Do
// not serialize the user, the source key or internal group configuration.
type KeyRebindTarget struct {
	User        *User
	Group       *Group
	FromGroupID *int64
	UserRate    *float64
}

func (s *APIKeyService) KeyRebindTarget(ctx context.Context, keyID, userID, groupID int64) (*KeyRebindTarget, error) {
	key, err := s.apiKeyRepo.GetByID(ctx, keyID)
	if err != nil {
		return nil, err
	}
	if key.UserID != userID {
		return nil, ErrAPIKeyNotFound
	}
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !user.IsActive() {
		return nil, ErrGroupNotAllowed
	}
	group, err := s.groupRepo.GetByIDLite(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if !s.canUserBindGroup(ctx, user, group) {
		return nil, ErrGroupNotAllowed
	}
	rates, err := s.GetDisplayUserGroupRates(ctx, userID)
	if err != nil {
		return nil, err
	}
	target := &KeyRebindTarget{User: user, Group: group, FromGroupID: key.GroupID}
	if rate, ok := rates[groupID]; ok {
		target.UserRate = &rate
	}
	return target, nil
}
