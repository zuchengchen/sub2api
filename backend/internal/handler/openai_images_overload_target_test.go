//go:build unit

package handler

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIImagesOverloadFairnessUsesSentModel(t *testing.T) {
	group := int64(37)
	account := pressureAccount(1, "first")
	alias := imagesOverloadTarget(&group, account, "gpt-image-2.5", "")
	explicit := imagesOverloadTarget(&group, pressureAccount(2, "second"), "gpt-image-2.5-sunburst", "")
	require.Equal(t, overloadRoute{group, "gpt-image-2.5-sunburst", "images"}, alias)
	require.Equal(t, alias, explicit)
	account.Credentials["model_mapping"] = map[string]any{
		"public":                 "gpt-image-2.5-flare",
		"channel":                "gpt-image-2.5",
		"gpt-image-2.5-sunburst": "unrelated",
	}
	require.Equal(t, alias, imagesOverloadTarget(&group, account, "public", "channel"))
	require.Equal(t, "gpt-image-2.5-flare", imagesOverloadTarget(&group, account, "public", "").model)
	require.NotEqual(t, alias, imagesOverloadTarget(&group, account, "public", "gpt-image-2.6"))
	require.Equal(t, overloadRoute{}, imagesOverloadTarget(nil, account, "public", "channel"))
	require.Equal(t, overloadRoute{}, imagesOverloadTarget(&group, nil, "public", "channel"))
	oauth := &service.Account{Type: service.AccountTypeOAuth, Platform: service.PlatformOpenAI}
	require.Equal(t, alias, imagesOverloadTarget(&group, oauth, "gpt-image-2.5", ""))
}
