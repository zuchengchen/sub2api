package service

const (
	TiboWelfareGroupName = "GPT-福利"
	TiboHealthyGroupName = "GPT-不降智"
)

// EffectiveModelAllowlist applies the customized policy to the request group,
// never to an account shared with other groups. Keep stored admin settings
// intact so renaming the group or reverting the policy restores those settings.
func (g *Group) EffectiveModelAllowlist() GroupModelAllowlist {
	if g == nil {
		return GroupModelAllowlist{}
	}
	if g.Platform == PlatformOpenAI && g.Name == TiboHealthyGroupName {
		models := []string{"*"}
		if g.ModelAllowlist.Enabled {
			// Exact selections also enumerate aliases behind wildcard account
			// mappings and opt in to Codex automatic modes.
			models = append(models, g.ModelAllowlist.Models...)
		}
		return GroupModelAllowlist{Enabled: true, Models: models}
	}
	return g.ModelAllowlist
}
