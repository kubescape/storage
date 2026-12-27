package softwarecomposition

import (
	"encoding/json"
	"testing"

	"github.com/anchore/syft/syft/license"
	"github.com/anchore/syft/syft/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLicenses_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    Licenses
		wantErr string
	}{
		{
			name:  "object slice format",
			input: `[{"value":"MIT","spdxExpression":"MIT","type":"declared","urls":["https://opensource.org/licenses/MIT"]}]`,
			want: Licenses{
				{
					Value:          "MIT",
					SPDXExpression: "MIT",
					Type:           LicenseType("declared"),
					URLs:           []string{"https://opensource.org/licenses/MIT"},
				},
			},
		},
		{
			name:  "legacy string slice fallback",
			input: `["MIT","Apache-2.0"]`,
			want: Licenses{
				{
					Value:          "MIT",
					SPDXExpression: "MIT",
					Type:           LicenseType(license.Declared),
				},
				{
					Value:          "Apache-2.0",
					SPDXExpression: "Apache-2.0",
					Type:           LicenseType(license.Declared),
				},
			},
		},
		{
			name:  "empty slice",
			input: `[]`,
			want:  Licenses{},
		},
		{
			name:    "invalid JSON scalar",
			input:   `123`,
			wantErr: "unable to unmarshal license",
		},
		{
			name:    "invalid JSON object",
			input:   `{"value":"MIT"}`,
			wantErr: "unable to unmarshal license",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got Licenses
			err := json.Unmarshal([]byte(tt.input), &got)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIDLikes_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    IDLikes
		wantErr bool
	}{
		{
			name:  "single string schema v2",
			input: `"debian"`,
			want:  IDLikes{"debian"},
		},
		{
			name:  "string slice",
			input: `["rhel","fedora"]`,
			want:  IDLikes{"rhel", "fedora"},
		},
		{
			name:  "empty slice",
			input: `[]`,
			want:  IDLikes{},
		},
		{
			name:    "invalid JSON number",
			input:   `42`,
			wantErr: true,
		},
		{
			name:    "invalid JSON object",
			input:   `{"id":"debian"}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got IDLikes
			err := json.Unmarshal([]byte(tt.input), &got)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPackageBasicDataFromV01011(t *testing.T) {
	t.Run("converts legacy string CPEs with syft-generated source", func(t *testing.T) {
		in := PackageBasicDataV01011{
			ID:       "pkg-1",
			Name:     "openssl",
			Version:  "3.0.0",
			Type:     "deb",
			FoundBy:  "dpkgdb-cataloger",
			Language: "c",
			PURL:     "pkg:deb/debian/openssl@3.0.0",
			Locations: []Location{
				{
					LocationData: LocationData{
						Coordinates: Coordinates{RealPath: "/var/lib/dpkg/status"},
					},
				},
			},
			Licenses: Licenses{{Value: "Apache-2.0"}},
			CPEs: []string{
				"cpe:2.3:a:openssl:openssl:3.0.0:*:*:*:*:*:*:*",
				"cpe:2.3:a:openssl_project:openssl:3.0.0:*:*:*:*:*:*:*",
			},
		}

		got := PackageBasicDataFromV01011(in)
		assert.Equal(t, in.ID, got.ID)
		assert.Equal(t, in.Name, got.Name)
		assert.Equal(t, in.Version, got.Version)
		assert.Equal(t, in.Type, got.Type)
		assert.Equal(t, in.FoundBy, got.FoundBy)
		assert.Equal(t, in.Language, got.Language)
		assert.Equal(t, in.PURL, got.PURL)
		assert.Equal(t, in.Locations, got.Locations)
		assert.Equal(t, in.Licenses, got.Licenses)
		assert.Equal(t, CPEs{
			{Value: "cpe:2.3:a:openssl:openssl:3.0.0:*:*:*:*:*:*:*", Source: "syft-generated"},
			{Value: "cpe:2.3:a:openssl_project:openssl:3.0.0:*:*:*:*:*:*:*", Source: "syft-generated"},
		}, got.CPEs)
	})

	t.Run("nil or empty CPEs produces empty CPEs slice", func(t *testing.T) {
		got := PackageBasicDataFromV01011(PackageBasicDataV01011{
			ID:   "pkg-2",
			Name: "empty-cpes",
			CPEs: nil,
		})
		assert.Empty(t, got.CPEs)
		assert.NotNil(t, got.CPEs)
	})
}

func TestExtractPreSchemaV9Metadata(t *testing.T) {
	tests := []struct {
		name       string
		sourceType string
		target     []byte
		want       interface{}
		wantErr    string
	}{
		{
			name:       "directory with quoted path",
			sourceType: "directory",
			target:     []byte(`"/var/app"`),
			want:       source.DirectoryMetadata{Path: "/var/app"},
		},
		{
			name:       "dir alias with unquoted path",
			sourceType: "dir",
			target:     []byte(`/var/app`),
			want:       source.DirectoryMetadata{Path: "/var/app"},
		},
		{
			name:       "file with quoted path",
			sourceType: "file",
			target:     []byte(`"/etc/os-release"`),
			want:       source.FileMetadata{Path: "/etc/os-release"},
		},
		{
			name:       "file with unquoted path",
			sourceType: "file",
			target:     []byte(`/etc/os-release`),
			want:       source.FileMetadata{Path: "/etc/os-release"},
		},
		{
			name:       "image with valid JSON metadata",
			sourceType: "image",
			target:     []byte(`{"userInput":"alpine:3.18"}`),
			want:       source.ImageMetadata{UserInput: "alpine:3.18"},
		},
		{
			name:       "image with invalid JSON",
			sourceType: "image",
			target:     []byte(`{invalid`),
			wantErr:    "invalid character",
		},
		{
			name:       "unsupported source type",
			sourceType: "archive",
			target:     []byte(`"/tmp/app.tar"`),
			wantErr:    "unsupported package metadata type",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractPreSchemaV9Metadata(tt.sourceType, tt.target)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSyftSource_UnmarshalJSON_PreSchemaV9(t *testing.T) {
	t.Run("dir target is normalized to directory", func(t *testing.T) {
		raw := `{"id":"src-1","type":"DIR","target":"/workspace/app"}`
		var src SyftSource
		require.NoError(t, json.Unmarshal([]byte(raw), &src))
		assert.Equal(t, "directory", src.Type)

		var meta source.DirectoryMetadata
		require.NoError(t, json.Unmarshal(src.Metadata, &meta))
		assert.Equal(t, "/workspace/app", meta.Path)
	})

	t.Run("unsupported pre-v9 target type returns error", func(t *testing.T) {
		raw := `{"id":"src-2","type":"unknown","target":"/tmp/foo"}`
		var src SyftSource
		err := json.Unmarshal([]byte(raw), &src)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported package metadata type")
	})
}

func TestUnpackPkgMetadata_LegacyRewrites(t *testing.T) {
	tests := []struct {
		name             string
		locations        []Location
		metadataType     string
		metadata         json.RawMessage
		wantMetadataType string
		wantErr          error
	}{
		{
			name:             "empty metadataType is a no-op",
			metadataType:     "",
			wantMetadataType: "",
		},
		{
			name: "HackageMetadataType with .yaml.lock rewrites to stack lock entry",
			locations: []Location{
				{LocationData: LocationData{Coordinates: Coordinates{RealPath: "/app/stack.yaml.lock"}}},
			},
			metadataType:     "HackageMetadataType",
			metadata:         json.RawMessage(`{}`),
			wantMetadataType: "haskell-hackage-stack-lock-entry",
		},
		{
			name: "HackageMetadataType with .yaml rewrites to stack entry",
			locations: []Location{
				{LocationData: LocationData{Coordinates: Coordinates{RealPath: "/app/stack.yaml"}}},
			},
			metadataType:     "HackageMetadataType",
			metadata:         json.RawMessage(`{}`),
			wantMetadataType: "haskell-hackage-stack-entry",
		},
		{
			name: "HackageMetadataType without yaml path stays unchanged",
			locations: []Location{
				{LocationData: LocationData{Coordinates: Coordinates{RealPath: "/app/cabal.project"}}},
			},
			metadataType:     "HackageMetadataType",
			metadata:         json.RawMessage(`{}`),
			wantMetadataType: "HackageMetadataType",
		},
		{
			name: "RpmMetadata with .rpm path rewrites to rpm-archive",
			locations: []Location{
				{LocationData: LocationData{Coordinates: Coordinates{RealPath: "/tmp/pkg.rpm"}}},
			},
			metadataType:     "RpmMetadata",
			metadata:         json.RawMessage(`{}`),
			wantMetadataType: "rpm-archive",
		},
		{
			name: "RpmMetadata without .rpm path stays RpmMetadata",
			locations: []Location{
				{LocationData: LocationData{Coordinates: Coordinates{RealPath: "/var/lib/rpm/Packages"}}},
			},
			metadataType:     "RpmMetadata",
			metadata:         json.RawMessage(`{}`),
			wantMetadataType: "RpmMetadata",
		},
		{
			name: "RustCargoPackageMetadata with Cargo.lock rewrites to rust-cargo-lock-entry",
			locations: []Location{
				{LocationData: LocationData{Coordinates: Coordinates{RealPath: "/src/Cargo.lock"}}},
			},
			metadataType:     "RustCargoPackageMetadata",
			metadata:         json.RawMessage(`{}`),
			wantMetadataType: "rust-cargo-lock-entry",
		},
		{
			name: "RustCargoPackageMetadata without cargo.lock rewrites to rust-cargo-audit-entry",
			locations: []Location{
				{LocationData: LocationData{Coordinates: Coordinates{RealPath: "/usr/local/bin/mybin"}}},
			},
			metadataType:     "RustCargoPackageMetadata",
			metadata:         json.RawMessage(`{}`),
			wantMetadataType: "rust-cargo-audit-entry",
		},
		{
			name:             "unknown metadata type preserves generic JSON and returns errUnknownMetadataType",
			metadataType:     "non-existent-metadata-type",
			metadata:         json.RawMessage(`{"custom":"value"}`),
			wantMetadataType: "non-existent-metadata-type",
			wantErr:          errUnknownMetadataType,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkg := &SyftPackage{
				PackageBasicData: PackageBasicData{
					Locations: tt.locations,
				},
			}
			err := unpackPkgMetadata(pkg, packageMetadataUnpacker{
				MetadataType: tt.metadataType,
				Metadata:     tt.metadata,
			})
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.Equal(t, tt.wantMetadataType, pkg.MetadataType)
				assert.JSONEq(t, string(tt.metadata), string(pkg.Metadata))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantMetadataType, pkg.MetadataType)
		})
	}
}
