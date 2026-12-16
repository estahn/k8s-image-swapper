package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheckRegistryConfigurationGeneric(t *testing.T) {
	tests := []struct {
		name    string
		generic Generic
		wantErr string
	}{
		{name: "anonymous", generic: Generic{Domain: "registry.example.com"}},
		{name: "password", generic: Generic{Domain: "registry.example.com:5000", Username: "u", Password: "p"}},
		{name: "password file", generic: Generic{Domain: "registry.example.com", Username: "u", PasswordFile: "/secret"}},
		{name: "missing domain", generic: Generic{}, wantErr: `requires a field "domain"`},
		{name: "domain with scheme", generic: Generic{Domain: "https://registry.example.com"}, wantErr: "without a scheme or path"},
		{name: "domain with path", generic: Generic{Domain: "registry.example.com/team"}, wantErr: "without a scheme or path"},
		{name: "password and password file", generic: Generic{Domain: "r", Username: "u", Password: "p", PasswordFile: "/f"}, wantErr: "only one of"},
		{name: "password without username", generic: Generic{Domain: "r", Password: "p"}, wantErr: `requires a field "username"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckRegistryConfiguration(Registry{Type: "generic", Generic: tt.generic})
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
