package setup

// Why an agent cannot be given memory. The strings are shown to the admin as is.
const (
	ReasonDreamer       = "dreamer"
	ReasonManaged       = "managed elsewhere"
	ReasonNoGroupAccess = "no group access"
	ReasonExcluded      = "excluded"
	ReasonNoImage       = "no image"
)

// Ineligible is one agent memory cannot be wired to, and why.
type Ineligible struct {
	AgentID   string `json:"agentId"`
	Name      string `json:"name"`
	GroupID   string `json:"groupId"`
	Reason    string `json:"reason"`
	ManagedBy string `json:"managedBy,omitempty"`
}

// IsDreamer reports whether the agent is one of this plugin's dreamers: bound in the
// dream store, or stamped with this plugin and holding the dreaming skill. A stamp
// alone is not enough — the plugin may make agents of other kinds.
func IsDreamer(a AgentState, dreamerIDs map[string]bool) bool {
	if dreamerIDs[a.ID] {
		return true
	}
	return a.ManagedBy == ManagedBy && Contains(a.Skills, DreamSkillName)
}

// managedElsewhere reports whether a managedBy stamp names another owner. The empty
// stamp and "user" both mean a person made the resource by hand — the hub treats them
// alike — and this plugin's own stamp is not "elsewhere".
func managedElsewhere(stamp string) bool {
	return stamp != "" && stamp != "user" && stamp != ManagedBy
}

// NeedsImage reports whether Eligibility's answer for the agent can depend on its
// image: false when a reason that outranks the image's stamp (dreamer, no image,
// excluded, the agent's own stamp) already rules it out. Callers read images only for
// agents that need one; the agents they skip get the same answer without it.
func NeedsImage(a AgentState, dreamerIDs map[string]bool, excluded []string) bool {
	return !IsDreamer(a, dreamerIDs) && a.ImageID != "" && !Contains(excluded, a.ID) && !managedElsewhere(a.ManagedBy)
}

// Eligibility splits agents into those memory can be wired to and those it cannot.
// Precedence of reasons: dreamer, no image, excluded, managed (the agent's stamp, then
// its image's), no group access. An image absent from images is not treated as managed,
// and a "user" stamp is not a manager.
func Eligibility(agents []AgentState, images map[string]ImageState, dreamerIDs map[string]bool, pluginGroups []string, excluded []string) (eligible []AgentState, ineligible []Ineligible) {
	for _, a := range agents {
		reason, managedBy := "", ""
		switch {
		case IsDreamer(a, dreamerIDs):
			reason = ReasonDreamer
		case a.ImageID == "":
			reason = ReasonNoImage
		case Contains(excluded, a.ID):
			reason = ReasonExcluded
		case managedElsewhere(a.ManagedBy):
			reason, managedBy = ReasonManaged, a.ManagedBy
		case managedElsewhere(images[a.ImageID].ManagedBy):
			reason, managedBy = ReasonManaged, images[a.ImageID].ManagedBy
		case !Contains(pluginGroups, a.GroupID):
			reason = ReasonNoGroupAccess
		}
		if reason == "" {
			eligible = append(eligible, a)
			continue
		}
		ineligible = append(ineligible, Ineligible{
			AgentID: a.ID, Name: a.Name, GroupID: a.GroupID, Reason: reason, ManagedBy: managedBy,
		})
	}
	return eligible, ineligible
}
