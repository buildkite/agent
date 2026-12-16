package configuration

import (
	"runtime"
	"strings"
	"testing"
)

func TestCacheValidate(t *testing.T) {
	literalKey := []KeyPart{{Source: SourceLiteral, Arg: "v1"}}

	tests := []struct {
		name    string
		cache   Cache
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid cache",
			cache: Cache{
				Name:        "node_modules",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules"},
			},
			wantErr: false,
		},
		{
			name: "valid cache with underscores and numbers, multiple paths",
			cache: Cache{
				Name:        "test_123",
				CacheKey:    literalKey,
				TargetPaths: []string{"./dist", "../cache"},
			},
			wantErr: false,
		},
		{
			name: "restore_mode if-empty",
			cache: Cache{
				Name:        "shared",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules"},
				RestoreMode: RestoreModeIfEmpty,
			},
			wantErr: false,
		},
		{
			name: "unknown restore_mode",
			cache: Cache{
				Name:        "shared",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules"},
				RestoreMode: "if_empty",
			},
			wantErr: true,
			errMsg:  `restore_mode "if_empty" is not supported`,
		},
		{
			name: "invalid name with hyphen",
			cache: Cache{
				Name:        "node-modules",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules"},
			},
			wantErr: true,
			errMsg:  "can only contain letters, numbers, and underscores",
		},
		{
			name: "invalid name with space",
			cache: Cache{
				Name:        "node modules",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules"},
			},
			wantErr: true,
			errMsg:  "can only contain letters, numbers, and underscores",
		},
		{
			name: "empty Name",
			cache: Cache{
				Name:        "",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules"},
			},
			wantErr: true,
			errMsg:  "name cannot be empty",
		},
		{
			name: "whitespace only ID",
			cache: Cache{
				Name:        "   ",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules"},
			},
			wantErr: true,
			errMsg:  "name cannot be empty",
		},
		{
			name: "single fallback_limit is valid",
			cache: Cache{
				Name: "node_modules",
				CacheKey: []KeyPart{
					{Source: SourceLiteral, Arg: "v1", FallbackLimit: true},
					{Source: SourceEnv, Arg: "FOO"},
				},
				TargetPaths: []string{"node_modules"},
			},
			wantErr: false,
		},
		{
			name: "multiple fallback_limit is invalid",
			cache: Cache{
				Name: "node_modules",
				CacheKey: []KeyPart{
					{Source: SourceLiteral, Arg: "v1", FallbackLimit: true},
					{Source: SourceEnv, Arg: "FOO", FallbackLimit: true},
				},
				TargetPaths: []string{"node_modules"},
			},
			wantErr: true,
			errMsg:  "fallback_limit may be set on at most one part",
		},
		{
			name: "empty cache_key",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    nil,
				TargetPaths: []string{"node_modules"},
			},
			wantErr: true,
			errMsg:  "cache_key cannot be empty",
		},
		{
			name: "no target paths",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{},
			},
			wantErr: true,
			errMsg:  "at least one target_paths entry must be specified",
		},
		{
			name: "empty target path",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{""},
			},
			wantErr: true,
			errMsg:  "target_paths[0] cannot be empty",
		},
		{
			name: "target path with null byte",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"invalid\x00path"},
			},
			wantErr: true,
			errMsg:  "target_paths[0] is not valid",
		},
		{
			name: "duplicate target paths",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"node_modules", "node_modules"},
			},
			wantErr: true,
			errMsg:  "is duplicated",
		},
		{
			name: "bare home target path",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"~"},
			},
			wantErr: true,
			errMsg:  "refers to an entire home, working, or root directory",
		},
		{
			name: "bare cwd target path",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"."},
			},
			wantErr: true,
			errMsg:  "refers to an entire home, working, or root directory",
		},
		{
			// A bare $ stays literal, so existing paths such as these keep working.
			name: "variable reference and literal dollar signs",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"${GOMODCACHE}/cache", "build$v1", `C:\$Recycle.Bin\x`, "a$"},
			},
			wantErr: false,
		},
		{
			name: "unterminated variable reference",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"${GOMODCACHE"},
			},
			wantErr: true,
			errMsg:  "target_paths[0]: unterminated ${",
		},
		{
			name: "empty variable reference",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"mods", "a${}b"},
			},
			wantErr: true,
			errMsg:  "target_paths[1]: invalid variable reference ${}",
		},
		{
			name: "shell default syntax is not supported",
			cache: Cache{
				Name:        "valid_id",
				CacheKey:    literalKey,
				TargetPaths: []string{"${GOMODCACHE:-/tmp/mods}"},
			},
			wantErr: true,
			errMsg:  "invalid variable reference ${GOMODCACHE:-/tmp/mods}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cache.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatal("Cache.Validate() expected error but got none")
				}
				if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("error message should contain %q, got %q", tt.errMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("Cache.Validate() should not return error: %v", err)
				}
			}
		})
	}
}

func TestIsValidPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{
			name: "valid relative path",
			path: "node_modules",
			want: true,
		},
		{
			name: "valid path with dots",
			path: "./dist",
			want: true,
		},
		{
			name: "valid path with parent directory",
			path: "../cache",
			want: true,
		},
		{
			name: "empty path",
			path: "",
			want: false,
		},
		{
			name: "whitespace only path",
			path: "   ",
			want: false,
		},
		{
			name: "path with null byte",
			path: "invalid\x00path",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isValidPath(tt.path)
			if got != tt.want {
				t.Errorf("isValidPath() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCacheValidateRejectsUNCShareRoot covers the Windows-only case: a UNC share
// root such as `\\server\share` is a bare volume root (filepath.Clean leaves it
// equal to the volume name, without a trailing separator) and must be rejected.
func TestCacheValidateRejectsUNCShareRoot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("UNC share roots are Windows-only")
	}
	c := Cache{
		Name:        "valid_id",
		CacheKey:    []KeyPart{{Source: SourceLiteral, Arg: "v1"}},
		TargetPaths: []string{`\\server\share`},
	}
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "refers to an entire home, working, or root directory") {
		t.Errorf("Validate() = %v, want whole-anchor rejection for a UNC share root", err)
	}
}
