package runtime

import (
	"strings"
	"testing"

	"github.com/mixaill76/n8n-sandlock-service/internal/codetask"
)

func TestValidateCodeSandboxOptions(t *testing.T) {
	validMemory := &CodeOptions{MemoryMB: codetask.MinSandboxMemoryMB}
	for _, tc := range []struct {
		name    string
		options CreateOptions
		wantErr string
	}{
		{
			name:    "valid",
			options: CreateOptions{Egress: EgressNone, CodeOpts: validMemory},
		},
		{
			name:    "memory below minimum",
			options: CreateOptions{Egress: EgressNone, CodeOpts: &CodeOptions{MemoryMB: codetask.MinSandboxMemoryMB - 1}},
			wantErr: "memory_mb must be at least",
		},
		{
			name:    "public egress",
			options: CreateOptions{Egress: EgressPublic, CodeOpts: validMemory},
			wantErr: "must have egress none",
		},
		{
			name:    "default egress",
			options: CreateOptions{CodeOpts: validMemory},
			wantErr: "must have egress none",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.options.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
