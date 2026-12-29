package setup

import "testing"

func TestEligibilityReasons(t *testing.T) {
	agents := []AgentState{
		{ID: "dream", ImageID: "i", GroupID: "g"},
		{ID: "noimg", GroupID: "g"},
		{ID: "excl", ImageID: "i", GroupID: "g"},
		{ID: "managed", ImageID: "i", GroupID: "g", ManagedBy: "plugin-forgejo"},
		{ID: "nogroup", ImageID: "i", GroupID: "other"},
		{ID: "ok", ImageID: "i", GroupID: "g"},
	}
	images := map[string]ImageState{"i": {ID: "i"}}
	elig, inel := Eligibility(agents, images, map[string]bool{"dream": true}, []string{"g"}, []string{"excl"})
	want := map[string]string{
		"dream": ReasonDreamer, "noimg": ReasonNoImage, "excl": ReasonExcluded,
		"managed": ReasonManaged, "nogroup": ReasonNoGroupAccess,
	}
	if len(elig) != 1 || elig[0].ID != "ok" {
		t.Fatalf("eligible = %+v", elig)
	}
	if len(inel) != len(want) {
		t.Fatalf("ineligible = %+v", inel)
	}
	for _, in := range inel {
		if in.Reason != want[in.AgentID] {
			t.Errorf("%s: reason %q, want %q", in.AgentID, in.Reason, want[in.AgentID])
		}
	}
	if inel[3].ManagedBy != "plugin-forgejo" {
		t.Errorf("ManagedBy = %q", inel[3].ManagedBy)
	}
}

func TestDreamerByBindingOrMarker(t *testing.T) {
	skill := []string{DreamSkillName}
	if !IsDreamer(AgentState{ID: "b"}, map[string]bool{"b": true}) {
		t.Error("bound id must be a dreamer")
	}
	if !IsDreamer(AgentState{ID: "m", ManagedBy: ManagedBy, Skills: skill}, nil) {
		t.Error("own stamp + dreaming skill must be a dreamer")
	}
	if IsDreamer(AgentState{ID: "m", ManagedBy: ManagedBy}, nil) {
		t.Error("own stamp without the skill is another kind of agent")
	}
	other := AgentState{ID: "f", ImageID: "i", GroupID: "g", ManagedBy: "plugin-forgejo", Skills: skill}
	if IsDreamer(other, nil) {
		t.Error("another plugin's stamp with the skill is not a dreamer")
	}
	_, inel := Eligibility([]AgentState{other}, nil, nil, []string{"g"}, nil)
	if len(inel) != 1 || inel[0].Reason != ReasonManaged {
		t.Errorf("ineligible = %+v", inel)
	}
}

func TestImageManagedElsewhereMakesAgentIneligible(t *testing.T) {
	a := AgentState{ID: "a", ImageID: "i", GroupID: "g"}
	images := map[string]ImageState{"i": {ID: "i", ManagedBy: "plugin-github"}}
	elig, inel := Eligibility([]AgentState{a}, images, nil, []string{"g"}, nil)
	if len(elig) != 0 || len(inel) != 1 || inel[0].Reason != ReasonManaged || inel[0].ManagedBy != "plugin-github" {
		t.Fatalf("elig=%+v inel=%+v", elig, inel)
	}
	// An image the map lacks is not managed.
	elig, _ = Eligibility([]AgentState{a}, nil, nil, []string{"g"}, nil)
	if len(elig) != 1 {
		t.Fatalf("missing image must not block: %+v", elig)
	}
}

func TestOwnPluginStampIsNotManagedElsewhere(t *testing.T) {
	own := AgentState{ID: "a", ImageID: "i", GroupID: "g", ManagedBy: ManagedBy}
	onOwnImage := AgentState{ID: "b", ImageID: "j", GroupID: "g"}
	images := map[string]ImageState{"i": {ID: "i"}, "j": {ID: "j", ManagedBy: ManagedBy}}
	elig, inel := Eligibility([]AgentState{own, onOwnImage}, images, nil, []string{"g"}, nil)
	if len(elig) != 2 || len(inel) != 0 {
		t.Fatalf("elig=%+v inel=%+v", elig, inel)
	}
}

func TestUserStampIsNotManagedElsewhere(t *testing.T) {
	byUser := AgentState{ID: "a", ImageID: "i", GroupID: "g", ManagedBy: "user"}
	onUserImage := AgentState{ID: "b", ImageID: "j", GroupID: "g"}
	images := map[string]ImageState{"i": {ID: "i"}, "j": {ID: "j", ManagedBy: "user"}}
	elig, inel := Eligibility([]AgentState{byUser, onUserImage}, images, nil, []string{"g"}, nil)
	if len(elig) != 2 || len(inel) != 0 {
		t.Fatalf("elig=%+v inel=%+v, want both eligible", elig, inel)
	}
}

func TestNeedsImageOnlyForAgentsNotRuledOutAlready(t *testing.T) {
	dreamers := map[string]bool{"dream": true}
	excluded := []string{"excl"}
	cases := map[string]AgentState{
		"dream":   {ID: "dream", ImageID: "i"},
		"noimg":   {ID: "noimg"},
		"excl":    {ID: "excl", ImageID: "i"},
		"managed": {ID: "managed", ImageID: "i", ManagedBy: "plugin-forgejo"},
	}
	for name, a := range cases {
		if NeedsImage(a, dreamers, excluded) {
			t.Errorf("%s: NeedsImage = true, want false", name)
		}
	}
	for _, a := range []AgentState{{ID: "ok", ImageID: "i"}, {ID: "u", ImageID: "i", ManagedBy: "user"}, {ID: "own", ImageID: "i", ManagedBy: ManagedBy}} {
		if !NeedsImage(a, dreamers, excluded) {
			t.Errorf("%s: NeedsImage = false, want true", a.ID)
		}
	}
}
