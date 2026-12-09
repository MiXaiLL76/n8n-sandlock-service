package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestLeaveOutVolumesAcceptsOptionalOnly(t *testing.T) {
	leftOut, accepted := leaveOutVolumes(nil)
	if !accepted || len(leftOut) != 0 {
		t.Fatalf("no volumes: %v, %v", leftOut, accepted)
	}

	leftOut, accepted = leaveOutVolumes([]requestedVolume{
		{Name: "assistant", MountPath: "/mnt/assistant", Optional: true},
		{Digest: "sha256:abc", MountPath: "/mnt/tools", Optional: true},
	})
	if !accepted || len(leftOut) != 2 {
		t.Fatalf("optional volumes: %v, %v", leftOut, accepted)
	}
	first := leftOut[0]
	if first.Name != "assistant" || first.MountPath != "/mnt/assistant" || !first.Optional || first.Attached || first.Reason != volumeNotFoundReason {
		t.Errorf("first volume = %+v", first)
	}

	if _, accepted := leaveOutVolumes([]requestedVolume{
		{Name: "assistant", MountPath: "/mnt/assistant", Optional: true},
		{Name: "needed", MountPath: "/mnt/needed"},
	}); accepted {
		t.Error("a volume that is not optional was accepted")
	}
}

func TestCreateSandboxRefusesRequiredVolume(t *testing.T) {
	router, _ := newTestGateway(t, "admin-key")
	response := doJSON(t, router, http.MethodPost, "/sandboxes", "admin-key",
		`{"volumes":[{"name":"needed","mount_path":"/mnt/needed"}]}`)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "volumes are not supported") {
		t.Fatalf("status %d, body %s", response.Code, response.Body.String())
	}
}

func TestCreateSandboxAcceptsOptionalVolume(t *testing.T) {
	router, _ := newTestGateway(t, "admin-key")
	response := doJSON(t, router, http.MethodPost, "/sandboxes", "admin-key",
		`{"volumes":[{"name":"assistant","mount_path":"/mnt/assistant","optional":true}]}`)
	// The test gateway has no runner that is ready, so the create goes on to
	// the capacity answer. It is not refused for its volumes.
	if response.Code == http.StatusBadRequest {
		t.Fatalf("status %d, body %s", response.Code, response.Body.String())
	}
}
