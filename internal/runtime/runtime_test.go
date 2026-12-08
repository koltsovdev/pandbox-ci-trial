package runtime

import "testing"

func TestSandboxSpecRequiresIdentityAndImage(t *testing.T) {
	valid := SandboxSpec{SessionID: "session", Image: "pandbox-sandbox:1"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid spec: %v", err)
	}
	for name, mutate := range map[string]func(*SandboxSpec){
		"session": func(s *SandboxSpec) { s.SessionID = "" },
		"image":   func(s *SandboxSpec) { s.Image = "" },
		"agent environment": func(s *SandboxSpec) {
			s.AgentEnvironment = []string{"SECRET=value"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := valid
			mutate(&spec)
			if spec.Validate() == nil {
				t.Fatal("invalid spec accepted")
			}
		})
	}
}
