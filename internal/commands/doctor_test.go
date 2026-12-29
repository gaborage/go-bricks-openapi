package commands

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gaborage/go-bricks-openapi/internal/models"
	"github.com/gaborage/go-bricks-openapi/internal/testutil"
)

// Test constants to avoid string duplication
const (
	msgExpectedError   = "Expected error but got none"
	msgExpectedNoError = "Expected no error but got: %v"
	msgFailedToCreate  = "Failed to create test file: %v"
	testMainGoFile     = "main.go"
	packageMainContent = "package main"
	msgUnexpectedError = "Unexpected error: %v"
	msgBelowMinimum    = "below minimum"
)

// Helper function to assert error expectations
func assertError(t *testing.T, err error, expectError bool) {
	t.Helper()
	if expectError && err == nil {
		t.Error(msgExpectedError)
	}
	if !expectError && err != nil {
		t.Errorf(msgExpectedNoError, err)
	}
}

// Helper function to create a test Go file
func createTestGoFile(t *testing.T, dir, filename, content string) {
	t.Helper()
	filePath := filepath.Join(dir, filename)
	err := os.WriteFile(filePath, []byte(content), 0644)
	if err != nil {
		t.Fatalf(msgFailedToCreate, err)
	}
}

func TestIsGoVersionSupported(t *testing.T) {
	tests := []struct {
		name     string
		version  string
		expected bool
	}{
		{
			name:     "supported version - exactly the floor",
			version:  minGoVersion, // the production floor const ("go1.26")
			expected: true,
		},
		{
			name:     "supported version - go1.26",
			version:  "go1.26",
			expected: true,
		},
		{
			name:     "supported version - go1.26.0",
			version:  "go1.26.0",
			expected: true,
		},
		{
			name:     "supported version - go1.26.1",
			version:  "go1.26.1",
			expected: true,
		},
		{
			name:     "supported version - go1.27.2",
			version:  "go1.27.2",
			expected: true,
		},
		{
			name:     "unsupported version - go1.25.9 (just below floor)",
			version:  "go1.25.9",
			expected: false,
		},
		{
			name:     "unsupported version - go1.25.1",
			version:  "go1.25.1",
			expected: false,
		},
		{
			name:     "unsupported version - go1.24.5",
			version:  "go1.24.5",
			expected: false,
		},
		{
			name:     "unsupported version - go1.22.0",
			version:  "go1.22.0",
			expected: false,
		},
		{
			name:     "unsupported version - go1.20.0",
			version:  "go1.20.0",
			expected: false,
		},
		{
			name:     "invalid format - missing go prefix",
			version:  "1.25.0",
			expected: false,
		},
		{
			name:     "invalid format - empty string",
			version:  "",
			expected: false,
		},
		{
			name:     "invalid format - malformed version",
			version:  "go1.25.x",
			expected: false,
		},
		{
			// Real Go RC toolchain format (no dot, no patch). A 1.26 RC IS the
			// 1.26 line, so it must satisfy the floor.
			name:     "release candidate of the floor - go1.26rc1",
			version:  "go1.26rc1",
			expected: true,
		},
		{
			name:     "release candidate below floor - go1.25rc1",
			version:  "go1.25rc1",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isGoVersionSupported(tt.version)
			if result != tt.expected {
				t.Errorf("isGoVersionSupported(%q) = %v, expected %v", tt.version, result, tt.expected)
			}
		})
	}
}

func TestCheckGoBricksCompatibility(t *testing.T) {
	// Create a temporary directory for testing
	tempDir := t.TempDir()

	tests := []struct {
		name         string
		goModContent string
		verbose      bool
		expectError  bool
	}{
		{
			name: "valid go-bricks dependency",
			goModContent: `module test-project

go 1.21

require (
	github.com/gaborage/go-bricks v1.0.0
	github.com/spf13/cobra v1.8.0
)
`,
			verbose:     false,
			expectError: false,
		},
		{
			name: "missing go-bricks dependency",
			goModContent: `module test-project

go 1.21

require (
	github.com/spf13/cobra v1.8.0
)
`,
			verbose:     false,
			expectError: true,
		},
		{
			// Pseudo-version (e.g. `go get @main`) must NOT be floor-failed: it can
			// track a commit ahead of the floor.
			name: "pseudo-version skips the floor",
			goModContent: `module test-project

go 1.25

require github.com/gaborage/go-bricks v0.0.0-20240101000000-abcdef123456
`,
			verbose:     false,
			expectError: false,
		},
		{
			name: "below-floor version fails",
			goModContent: `module test-project

go 1.25

require github.com/gaborage/go-bricks v0.12.0
`,
			verbose:     false,
			expectError: true,
		},
		{
			name: "verbose mode with go-bricks",
			goModContent: "module test-project\n\ngo 1.26.0\n\nrequire (\n\tgithub.com/gaborage/go-bricks " +
				verifiedGoBricksVer + "\n)\n",
			verbose:     true,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temporary go.mod file
			goModPath := filepath.Join(tempDir, goModFile)
			err := os.WriteFile(goModPath, []byte(tt.goModContent), 0644)
			if err != nil {
				t.Fatalf("Failed to create test go.mod: %v", err)
			}

			// Test the function
			err = checkGoBricksCompatibility(goModPath, tt.verbose)
			assertError(t, err, tt.expectError)

			// Clean up
			os.Remove(goModPath)
		})
	}
}

func TestCheckGoBricksCompatibilityFileNotFound(t *testing.T) {
	err := checkGoBricksCompatibility(filepath.Join("nonexistent", "go.mod"), false)
	if err == nil {
		t.Error("Expected error for nonexistent file, but got none")
	}
}

func TestCheckProjectStructureValidProject(t *testing.T) {
	tempDir := t.TempDir()
	createTestGoFile(t, tempDir, testMainGoFile, packageMainContent)

	err := checkProjectStructure(tempDir)
	assertError(t, err, false)
}

func TestCheckProjectStructureValidProjectWithSubdirectory(t *testing.T) {
	tempDir := t.TempDir()
	subDir := filepath.Join(tempDir, "internal")
	err := os.MkdirAll(subDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create subdirectory: %v", err)
	}

	createTestGoFile(t, subDir, "handler.go", "package internal")

	err = checkProjectStructure(tempDir)
	assertError(t, err, false)
}

func TestCheckProjectStructureNonexistentDirectory(t *testing.T) {
	err := checkProjectStructure(filepath.Join("nonexistent", "directory"))
	assertError(t, err, true)
}

func TestCheckProjectStructureNoGoFiles(t *testing.T) {
	tempDir := t.TempDir()
	createTestGoFile(t, tempDir, "README.md", "# Test")

	err := checkProjectStructure(tempDir)
	assertError(t, err, true)
}

func TestRunDoctor(t *testing.T) {
	// Create a temporary project structure
	tempDir := t.TempDir()

	// Create a valid go.mod
	goModContent := `module test-project

go 1.21

require github.com/gaborage/go-bricks v1.0.0
`
	err := os.WriteFile(filepath.Join(tempDir, goModFile), []byte(goModContent), 0644)
	if err != nil {
		t.Fatalf("Failed to create go.mod: %v", err)
	}

	// Create a test Go file
	err = os.WriteFile(filepath.Join(tempDir, testMainGoFile), []byte(packageMainContent), 0644)
	if err != nil {
		t.Fatalf("Failed to create main.go: %v", err)
	}

	tests := []struct {
		name        string
		opts        *DoctorOptions
		expectError bool
	}{
		{
			name: "valid project structure",
			opts: &DoctorOptions{
				ProjectRoot: tempDir,
				Verbose:     false,
			},
			expectError: false,
		},
		{
			name: "verbose mode",
			opts: &DoctorOptions{
				ProjectRoot: tempDir,
				Verbose:     true,
			},
			expectError: false,
		},
		{
			name: "nonexistent project",
			opts: &DoctorOptions{
				ProjectRoot: filepath.Join("nonexistent", "path"),
				Verbose:     false,
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runDoctor(tt.opts)
			assertError(t, err, tt.expectError)
		})
	}
}

func TestNewDoctorCommand(t *testing.T) {
	cmd := NewDoctorCommand()

	if cmd == nil {
		t.Fatal("NewDoctorCommand() returned nil")
	}

	if cmd.Use != "doctor" {
		t.Errorf("Expected Use 'doctor', got %s", cmd.Use)
	}

	if cmd.Short == "" {
		t.Error("Command should have a short description")
	}

	if cmd.Long == "" {
		t.Error("Command should have a long description")
	}

	if cmd.RunE == nil {
		t.Error("Command should have a RunE function")
	}

	// Check that flags are registered
	projectFlag := cmd.Flags().Lookup("project")
	if projectFlag == nil {
		t.Error("Missing --project flag")
	}

	verboseFlag := cmd.Flags().Lookup("verbose")
	if verboseFlag == nil {
		t.Error("Missing --verbose flag")
	}
}

func TestResolveProjectPath(t *testing.T) {
	tests := []struct {
		name        string
		projectRoot string
		expectError bool
		checkResult func(t *testing.T, result string)
	}{
		{
			name:        "absolute path unchanged",
			projectRoot: "/tmp/test",
			expectError: false,
			checkResult: checkResolvedAbsolutePath("/tmp/test"),
		},
		{
			name:        "relative path converted",
			projectRoot: ".",
			expectError: false,
			checkResult: checkPathIsAbsolute,
		},
		{
			name:        "relative subdirectory",
			projectRoot: "./subdir",
			expectError: false,
			checkResult: checkPathIsAbsoluteWithSubdirSuffix,
		},
		{
			name:        "path cleaning",
			projectRoot: "/tmp/test/../project",
			expectError: false,
			checkResult: checkResolvedAbsolutePath("/tmp/project"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := resolveProjectPath(tt.projectRoot)
			assertError(t, err, tt.expectError)
			if !tt.expectError && tt.checkResult != nil {
				tt.checkResult(t, result)
			}
		})
	}
}

// checkResolvedAbsolutePath returns a checker that asserts the resolved path
// equals filepath.Abs(expected). Windows absolute paths include drive letters,
// so we round-trip the expected value through filepath.Abs for comparison.
func checkResolvedAbsolutePath(expected string) func(*testing.T, string) {
	return func(t *testing.T, result string) {
		absExpected, err := filepath.Abs(expected)
		if err != nil {
			t.Fatalf("Failed to resolve expected path: %v", err)
		}
		if result != absExpected {
			t.Errorf("Expected %s, got %s", absExpected, result)
		}
	}
}

func checkPathIsAbsolute(t *testing.T, result string) {
	if !filepath.IsAbs(result) {
		t.Errorf("Expected absolute path, got %s", result)
	}
}

func checkPathIsAbsoluteWithSubdirSuffix(t *testing.T, result string) {
	checkPathIsAbsolute(t, result)
	if !strings.HasSuffix(result, "subdir") {
		t.Errorf("Expected path ending with 'subdir', got %s", result)
	}
}

func TestValidatePath(t *testing.T) {
	tempDir := t.TempDir()

	tests := []struct {
		name        string
		path        string
		expectError bool
	}{
		{
			name:        "existing directory",
			path:        tempDir,
			expectError: false,
		},
		{
			name:        "nonexistent path",
			path:        filepath.Join("nonexistent", "path"),
			expectError: true,
		},
		{
			name:        "empty path",
			path:        "",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePath(tt.path)
			assertError(t, err, tt.expectError)
		})
	}
}

func TestCheckGoBricksCompatibilityWithRelativePaths(t *testing.T) {
	// Create a temporary directory and go.mod
	tempDir := t.TempDir()
	goModContent := `module test-project

go 1.21

require github.com/gaborage/go-bricks v1.0.0
`
	goModPath := filepath.Join(tempDir, goModFile)
	err := os.WriteFile(goModPath, []byte(goModContent), 0644)
	if err != nil {
		t.Fatalf("Failed to create test go.mod: %v", err)
	}

	// Change to temp directory to test relative paths
	originalWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Failed to get working directory: %v", err)
	}
	defer func() {
		os.Chdir(originalWd)
	}()

	err = os.Chdir(tempDir)
	if err != nil {
		t.Fatalf("Failed to change to temp directory: %v", err)
	}

	tests := []struct {
		name        string
		goModPath   string
		expectError bool
	}{
		{
			name:        "relative path - should work now",
			goModPath:   "./go.mod",
			expectError: false,
		},
		{
			name:        "current directory go.mod",
			goModPath:   goModFile,
			expectError: false,
		},
		{
			name:        "absolute path",
			goModPath:   goModPath,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkGoBricksCompatibility(tt.goModPath, false)
			assertError(t, err, tt.expectError)
		})
	}
}

func TestCheckGoBricksCompatibilitySecurityCases(t *testing.T) {
	tests := []struct {
		name        string
		goModPath   string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "path traversal attempt",
			goModPath:   filepath.Join("tmp", "..", "etc", "passwd"),
			expectError: true,
			errorMsg:    "invalid go.mod path: must end with 'go.mod'",
		},
		{
			name:        "invalid filename",
			goModPath:   filepath.Join("tmp", "notgomod.txt"),
			expectError: true,
			errorMsg:    "invalid go.mod path: must end with 'go.mod'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkGoBricksCompatibility(tt.goModPath, false)
			if !tt.expectError {
				t.Errorf("Expected no error, got: %v", err)
				return
			}
			if err == nil {
				t.Errorf("Expected error containing %q, got: %v", tt.errorMsg, err)
			}
		})
	}
}

func TestCheckProjectStructureWithRelativePaths(t *testing.T) {
	tempDir := t.TempDir()
	createTestGoFile(t, tempDir, testMainGoFile, packageMainContent)

	// Change to parent directory to test relative paths
	parentDir := filepath.Dir(tempDir)
	originalWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Failed to get working directory: %v", err)
	}
	defer func() {
		os.Chdir(originalWd)
	}()

	err = os.Chdir(parentDir)
	if err != nil {
		t.Fatalf("Failed to change to parent directory: %v", err)
	}

	// Test with relative path
	relativePath := "./" + filepath.Base(tempDir)
	err = checkProjectStructure(relativePath)
	assertError(t, err, false)
}

func TestCheckProjectStructureWithDeepDirectories(t *testing.T) {
	tempDir := t.TempDir()

	// Create nested directory structure
	deepDir := filepath.Join(tempDir, "internal", "handlers", "v1")
	err := os.MkdirAll(deepDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create deep directory: %v", err)
	}

	// Create Go file in deep directory
	createTestGoFile(t, deepDir, "handler.go", "package v1")

	// Should find Go files even in deeply nested directories
	err = checkProjectStructure(tempDir)
	assertError(t, err, false)
}

func TestCheckProjectStructureSkipsVendorAndHidden(t *testing.T) {
	tempDir := t.TempDir()

	// Create vendor directory with Go files (should be skipped)
	vendorDir := filepath.Join(tempDir, "vendor")
	err := os.MkdirAll(vendorDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create vendor directory: %v", err)
	}
	createTestGoFile(t, vendorDir, "vendor.go", "package vendor")

	// Create hidden directory with Go files (should be skipped)
	hiddenDir := filepath.Join(tempDir, ".git")
	err = os.MkdirAll(hiddenDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create .git directory: %v", err)
	}
	createTestGoFile(t, hiddenDir, "git.go", "package git")

	// Should report no Go files found since vendor and hidden dirs are skipped
	err = checkProjectStructure(tempDir)
	assertError(t, err, true) // Should error because no valid Go files found

	// Now add a valid Go file
	createTestGoFile(t, tempDir, "main.go", "package main")
	err = checkProjectStructure(tempDir)
	assertError(t, err, false) // Should succeed now
}

func TestRunDoctorMissingGoMod(t *testing.T) {
	tempDir := t.TempDir()

	// Create a test Go file but no go.mod
	createTestGoFile(t, tempDir, testMainGoFile, packageMainContent)

	opts := &DoctorOptions{
		ProjectRoot: tempDir,
		Verbose:     false,
	}

	err := runDoctor(opts)
	if err == nil {
		t.Error("Expected error for missing go.mod, but got none")
	}
}

func TestCheckProjectStructureErrors(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T) string
		expectError bool
	}{
		{
			name: "glob error simulation - empty directory",
			setup: func(t *testing.T) string {
				tempDir := t.TempDir()
				// Create a directory with no Go files to trigger the "no Go files found" error
				return tempDir
			},
			expectError: true,
		},
		{
			name: "directory with only non-Go files",
			setup: func(t *testing.T) string {
				tempDir := t.TempDir()
				// Create some non-Go files
				err := os.WriteFile(filepath.Join(tempDir, "README.md"), []byte("# Test"), 0644)
				if err != nil {
					t.Fatalf(msgFailedToCreate, err)
				}
				err = os.WriteFile(filepath.Join(tempDir, "config.json"), []byte("{}"), 0644)
				if err != nil {
					t.Fatalf(msgFailedToCreate, err)
				}
				return tempDir
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := tt.setup(t)
			err := checkProjectStructure(dir)
			assertError(t, err, tt.expectError)
		})
	}
}

func TestRunDoctorUnsupportedGoVersion(t *testing.T) {
	tempDir := t.TempDir()
	createTestGoFile(t, tempDir, testMainGoFile, packageMainContent)
	err := os.WriteFile(filepath.Join(tempDir, goModFile), []byte(`module test

go 1.21

require github.com/gaborage/go-bricks v1.0.0
`), 0644)
	if err != nil {
		t.Fatalf(msgFailedToCreate, err)
	}

	// Just below the go1.26 floor, so the failure message is pinned too.
	opts := &DoctorOptions{
		ProjectRoot: tempDir,
		GoVersion:   "go1.25.9",
	}

	out := testutil.CaptureStdout(t, func() { err = runDoctor(opts) })
	assertError(t, err, true)
	if !strings.Contains(out, "Go 1.26+ required") {
		t.Errorf("expected the Go floor failure message, got:\n%s", out)
	}
}

func TestRunDoctorFailsOnMissingGoBricks(t *testing.T) {
	tempDir := t.TempDir()
	createTestGoFile(t, tempDir, testMainGoFile, packageMainContent)
	err := os.WriteFile(filepath.Join(tempDir, goModFile), []byte(`module test

go 1.25

require github.com/spf13/cobra v1.8.0
`), 0644)
	if err != nil {
		t.Fatalf(msgFailedToCreate, err)
	}

	opts := &DoctorOptions{
		ProjectRoot: tempDir,
		GoVersion:   minGoVersion,
		Verbose:     true,
	}

	// A missing go-bricks dependency is now a hard failure (PR13).
	err = runDoctor(opts)
	assertError(t, err, true)
}

// writeProject writes a go.mod and a single .go file into a fresh temp dir.
func writeProject(t *testing.T, goMod, goSrc string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, goModFile), []byte(goMod), 0644); err != nil {
		t.Fatalf(msgFailedToCreate, err)
	}
	createTestGoFile(t, dir, testMainGoFile, goSrc)
	return dir
}

// TestRunDoctorZeroModulesIsCaveat verifies that a project with the dependency
// present but no discovered modules emits a warning and the caveat banner —
// not the unconditional green banner — yet does not fail the run (PR13 #2).
func TestRunDoctorZeroModulesIsCaveat(t *testing.T) {
	dir := writeProject(t,
		"module test\n\ngo 1.26.0\n\nrequire github.com/gaborage/go-bricks "+verifiedGoBricksVer+"\n",
		packageMainContent) // package main, no go-bricks module

	opts := &DoctorOptions{ProjectRoot: dir, GoVersion: minGoVersion}

	var runErr error
	out := testutil.CaptureStdout(t, func() { runErr = runDoctor(opts) })

	if runErr != nil {
		t.Errorf("zero modules should be a caveat, not a hard error: %v", runErr)
	}
	if !strings.Contains(out, "no go-bricks modules discovered") {
		t.Errorf("expected a zero-modules warning, got:\n%s", out)
	}
	if !strings.Contains(out, "Ready with caveats") {
		t.Errorf("expected the caveat banner, got:\n%s", out)
	}
	if strings.Contains(out, "All checks passed") {
		t.Errorf("unconditional green banner must not appear for a zero-module project:\n%s", out)
	}
}

// stubModuleSrc is a full go-bricks module (Name/Init/Shutdown/RegisterRoutes,
// importing github.com/gaborage/go-bricks/server) whose RegisterRoutes body is
// empty. The analyzer discovers ModuleCount=1, RouteCount=0 — unlike a bare
// struct with only an empty RegisterRoutes, which the analyzer does not count
// as a module at all (ModuleCount=0), silently exercising the no-modules path
// instead of the modules-but-no-routes path this stub is meant to cover.
const stubModuleSrc = `package svc

import (
	"github.com/gaborage/go-bricks/app"
	"github.com/gaborage/go-bricks/server"
)

type Module struct{}

func (m *Module) Name() string                    { return "svc" }
func (m *Module) Init(deps *app.ModuleDeps) error { return nil }
func (m *Module) Shutdown() error                 { return nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
}
`

// TestRunDoctorModulesButNoRoutesIsCaveat verifies that a project with a
// discovered module whose RegisterRoutes registers no routes emits the
// modules-but-no-routes caveat and the caveat banner — not the unconditional
// green banner (PLAN013 defect 1: doctor was missing this case entirely).
func TestRunDoctorModulesButNoRoutesIsCaveat(t *testing.T) {
	dir := writeProject(t,
		"module test\n\ngo 1.26.0\n\nrequire github.com/gaborage/go-bricks "+verifiedGoBricksVer+"\n",
		stubModuleSrc)
	opts := &DoctorOptions{ProjectRoot: dir, GoVersion: minGoVersion}

	var runErr error
	out := testutil.CaptureStdout(t, func() { runErr = runDoctor(opts) })

	if runErr != nil {
		t.Errorf("modules-but-no-routes should be a caveat, not a hard error: %v", runErr)
	}
	if !strings.Contains(out, "modules discovered but no routes") {
		t.Errorf("expected a modules-but-no-routes warning, got:\n%s", out)
	}
	if !strings.Contains(out, "Ready with caveats") {
		t.Errorf("expected the caveat banner, got:\n%s", out)
	}
	if strings.Contains(out, "All checks passed") {
		t.Errorf("unconditional green banner must not appear for a modules-but-no-routes project:\n%s", out)
	}
}

// TestRunDoctorFailsBelowGoBricksFloor verifies a below-floor go-bricks version
// is a hard failure (PR13 #3).
func TestRunDoctorFailsBelowGoBricksFloor(t *testing.T) {
	dir := writeProject(t,
		"module test\n\ngo 1.25\n\nrequire github.com/gaborage/go-bricks v0.12.0\n",
		packageMainContent)

	opts := &DoctorOptions{ProjectRoot: dir, GoVersion: minGoVersion}

	var runErr error
	out := testutil.CaptureStdout(t, func() { runErr = runDoctor(opts) })

	assertError(t, runErr, true)
	if !strings.Contains(out, msgBelowMinimum) {
		t.Errorf("expected a below-minimum version message, got:\n%s", out)
	}
}

func TestCheckProjectStructureWalkError(t *testing.T) {
	tempDir := t.TempDir()
	originalWalk := walkDirFn
	walkDirFn = func(string, fs.WalkDirFunc) error {
		return errors.New("walk failure")
	}
	t.Cleanup(func() { walkDirFn = originalWalk })

	err := checkProjectStructure(tempDir)
	if err == nil {
		t.Fatal("Expected error from checkProjectStructure when walkDir fails")
	}
	if !strings.Contains(err.Error(), "failed to walk project directory") {
		t.Errorf(msgUnexpectedError, err)
	}
}

func TestValidatePathPropagatesStatError(t *testing.T) {
	originalStat := statFn
	statFn = func(string) (os.FileInfo, error) {
		return nil, errors.New("permission denied")
	}
	t.Cleanup(func() { statFn = originalStat })

	err := validatePath(filepath.Join("restricted", "path"))
	if err == nil {
		t.Fatal("Expected error from validatePath when stat fails")
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Errorf(msgUnexpectedError, err)
	}
}

func TestValidateAndResolvePathSymlinkError(t *testing.T) {
	originalEval := evalSymlinksFn
	evalSymlinksFn = func(string) (string, error) {
		return "", errors.New("symlink loop")
	}
	t.Cleanup(func() { evalSymlinksFn = originalEval })

	_, err := validateAndResolvePath(filepath.Join(t.TempDir(), goModFile))
	if err == nil {
		t.Fatal("Expected error from validateAndResolvePath when EvalSymlinks fails")
	}
	if !strings.Contains(err.Error(), "failed to resolve symbolic links") {
		t.Errorf(msgUnexpectedError, err)
	}
}

func TestValidateAndResolvePathNullByte(t *testing.T) {
	_, err := validateAndResolvePath("go\x00.mod")
	if err == nil {
		t.Fatal("Expected error for path containing null byte")
	}
	if !strings.Contains(err.Error(), "invalid path") {
		t.Errorf(msgUnexpectedError, err)
	}
}

func TestCheckGoBricksCompatibilityReadError(t *testing.T) {
	originalRead := readFileFn
	readFileFn = func(string) ([]byte, error) {
		return nil, errors.New("boom")
	}
	t.Cleanup(func() { readFileFn = originalRead })

	tempDir := t.TempDir()
	path := filepath.Join(tempDir, goModFile)
	if err := os.WriteFile(path, []byte("module test\n"), 0644); err != nil {
		t.Fatalf(msgFailedToCreate, err)
	}

	err := checkGoBricksCompatibility(path, false)
	if err == nil {
		t.Fatal("Expected error when reading go.mod fails")
	}
	if !strings.Contains(err.Error(), "failed to read go.mod") {
		t.Errorf(msgUnexpectedError, err)
	}
}

// Changeset 7: Enhanced Doctor Command Tests

func TestParseGoBricksVersion(t *testing.T) {
	tests := []struct {
		name            string
		goModContent    string
		expectedVersion string
		expectedReplace bool
		expectError     bool
	}{
		{
			name: "semantic version",
			goModContent: `module test
require github.com/gaborage/go-bricks v0.13.0
`,
			expectedVersion: "v0.13.0",
			expectedReplace: false,
			expectError:     false,
		},
		{
			name: "version with indirect comment",
			goModContent: `module test
require github.com/gaborage/go-bricks v0.6.1 // indirect
`,
			expectedVersion: "v0.6.1",
			expectedReplace: false,
			expectError:     false,
		},
		{
			name: "replace directive",
			goModContent: `module test
replace github.com/gaborage/go-bricks => ../local-go-bricks
require github.com/gaborage/go-bricks v0.0.0
`,
			expectedVersion: "../local-go-bricks",
			expectedReplace: true,
			expectError:     false,
		},
		{
			name: "no go-bricks dependency",
			goModContent: `module test
require github.com/other/package v1.0.0
`,
			expectedVersion: "",
			expectedReplace: false,
			expectError:     true,
		},
		{
			name: "commented out require",
			goModContent: `module test
// require github.com/gaborage/go-bricks v0.5.0
`,
			expectedVersion: "",
			expectedReplace: false,
			expectError:     true,
		},
		{
			// A lookalike module path must NOT be matched as go-bricks.
			name: "lookalike module is not matched",
			goModContent: `module test
require github.com/example/not-go-bricks-wrapper v1.2.3
`,
			expectedVersion: "",
			expectedReplace: false,
			expectError:     true,
		},
		{
			name: "block require form",
			goModContent: `module test
require (
	github.com/gaborage/go-bricks v0.20.0
	github.com/spf13/cobra v1.8.0
)
`,
			expectedVersion: "v0.20.0",
			expectedReplace: false,
			expectError:     false,
		},
		{
			name: "block replace form",
			goModContent: `module test
require github.com/gaborage/go-bricks v0.0.0
replace (
	github.com/gaborage/go-bricks => ../local-go-bricks
)
`,
			expectedVersion: "../local-go-bricks",
			expectedReplace: true,
			expectError:     false,
		},
		{
			// A versioned replace whose Old.Version matches the require line
			// DOES apply (MVS would select exactly that version) — replace wins.
			name: "versioned replace matching the required version applies",
			goModContent: `module test
require github.com/gaborage/go-bricks v0.50.0
replace github.com/gaborage/go-bricks v0.50.0 => ../local-go-bricks
`,
			expectedVersion: "../local-go-bricks",
			expectedReplace: true,
			expectError:     false,
		},
		{
			// A versioned replace whose Old.Version does NOT match the require
			// line is inert (Go would never select v0.10.0 when v0.50.0 is
			// required), so it must not win: the require version is reported
			// verbatim and the floor is NOT skipped.
			name: "versioned replace not matching the required version is inert",
			goModContent: `module test
require github.com/gaborage/go-bricks v0.50.0
replace github.com/gaborage/go-bricks v0.10.0 => ../local-go-bricks
`,
			expectedVersion: "v0.50.0",
			expectedReplace: false,
			expectError:     false,
		},
		{
			// A versioned replace with no matching require at all: the replace
			// is inert (nothing to apply to) and go-bricks is effectively absent.
			name: "versioned replace with no require falls through to missing",
			goModContent: `module test
replace github.com/gaborage/go-bricks v0.10.0 => ../local-go-bricks
`,
			expectedVersion: "",
			expectedReplace: false,
			expectError:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			version, isReplace, err := parseGoBricksVersion("go.mod", []byte(tt.goModContent))

			if tt.expectError && err == nil {
				t.Error(msgExpectedError)
				return
			}
			if !tt.expectError && err != nil {
				t.Errorf("Expected no error, got %v", err)
				return
			}
			if version != tt.expectedVersion {
				t.Errorf("Expected version %q, got %q", tt.expectedVersion, version)
			}
			if isReplace != tt.expectedReplace {
				t.Errorf("Expected isReplace %v, got %v", tt.expectedReplace, isReplace)
			}
		})
	}
}

// TestParseGoBricksVersionUnversionedReplaceNoRequireIsMissing is a CodeRabbit
// PR #36 follow-up to PLAN013 defect 2: per the Go Modules Reference, a
// replace whose left-side module is not required by the main module or any
// dependency has NO effect — it does not add the module to the build. So an
// unversioned `replace go-bricks => ...` with no matching `require go-bricks`
// does not actually depend on go-bricks at all; the correct verdict is
// errGoBricksMissing (isReplace=false), not "replace wins / skip the floor".
func TestParseGoBricksVersionUnversionedReplaceNoRequireIsMissing(t *testing.T) {
	goModContent := `module test
replace github.com/gaborage/go-bricks => ../local-go-bricks
`
	version, isReplace, err := parseGoBricksVersion("go.mod", []byte(goModContent))

	if !errors.Is(err, errGoBricksMissing) {
		t.Fatalf("expected errGoBricksMissing for an inert unversioned replace with no require, got %v", err)
	}
	if isReplace {
		t.Error("expected isReplace=false for an inert (non-required) unversioned replace, got true")
	}
	if version != "" {
		t.Errorf("expected empty version, got %q", version)
	}
}

// TestResolveGoBricksStatusInertReplaceIsBelowFloor is the security-of-the-gate
// assertion for PLAN013 defect 2: a version-scoped replace that does not match
// the require line (so Go itself would never apply it) must NOT bypass the
// version floor. Before the fix, ANY replace of go-bricks reported
// verdictReplace regardless of Old.Version, so this below-floor require would
// have wrongly skipped the floor; after the fix it must resolve to
// verdictBelowFloor.
func TestResolveGoBricksStatusInertReplaceIsBelowFloor(t *testing.T) {
	tempDir := t.TempDir()
	goModPath := filepath.Join(tempDir, goModFile)
	goModContent := `module test

go 1.25

require github.com/gaborage/go-bricks v0.30.0
replace github.com/gaborage/go-bricks v0.10.0 => ../local-go-bricks
`
	if err := os.WriteFile(goModPath, []byte(goModContent), 0644); err != nil {
		t.Fatalf(msgFailedToCreate, err)
	}

	st := resolveGoBricksStatus(goModPath)
	if st.verdict != verdictBelowFloor {
		t.Fatalf("expected verdictBelowFloor for an inert version-scoped replace with a below-floor require, got verdict=%v version=%q err=%v",
			st.verdict, st.version, st.err)
	}
	if st.version != "v0.30.0" {
		t.Errorf("expected the require version %q to be reported (replace is inert), got %q", "v0.30.0", st.version)
	}
}

func TestCheckVersionCompatibility(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "at the floor",
			version:     minGoBricksVer,
			expectError: false,
		},
		{
			name:        "verified version is above the floor",
			version:     verifiedGoBricksVer,
			expectError: false,
		},
		{
			name:        "at the floor without v prefix",
			version:     strings.TrimPrefix(minGoBricksVer, "v"),
			expectError: false,
		},
		{
			name:        "just below the floor (v0.44.9)",
			version:     "v0.44.9",
			expectError: true,
			errorMsg:    msgBelowMinimum,
		},
		{
			name:        "old floor (v0.13.0) is now below",
			version:     "v0.13.0",
			expectError: true,
			errorMsg:    msgBelowMinimum,
		},
		{
			name:        "invalid semver",
			version:     "not-a-version",
			expectError: true,
			errorMsg:    "invalid semantic version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkVersionCompatibility(tt.version)

			if tt.expectError {
				if err == nil {
					t.Errorf(msgUnexpectedError, "expected error but got none")
					return
				}
				if !strings.Contains(err.Error(), tt.errorMsg) {
					t.Errorf("Expected error containing %q, got %q", tt.errorMsg, err.Error())
				}
			} else if err != nil {
				t.Errorf(msgUnexpectedError, err)
			}
		})
	}
}

func TestCalculateProjectStats(t *testing.T) {
	tests := []struct {
		name               string
		project            *models.Project
		expectedModules    int
		expectedRoutes     int
		expectedTyped      int
		expectedUntypedLen int
	}{
		{
			name: "empty project",
			project: &models.Project{
				Modules: []models.Module{},
			},
			expectedModules:    0,
			expectedRoutes:     0,
			expectedTyped:      0,
			expectedUntypedLen: 0,
		},
		{
			name: "all typed routes",
			project: &models.Project{
				Modules: []models.Module{
					{
						Name: "users",
						Routes: []models.Route{
							{
								Method:      "POST",
								Path:        "/users",
								HandlerName: "createUser",
								Request: &models.TypeInfo{
									Name: "CreateUserReq",
									Fields: []models.FieldInfo{
										{Name: "Name", Shape: prim("string")},
									},
								},
								Response: &models.TypeInfo{
									Name: "User",
									Fields: []models.FieldInfo{
										{Name: "ID", Shape: prim("int64")},
									},
								},
							},
						},
					},
				},
			},
			expectedModules:    1,
			expectedRoutes:     1,
			expectedTyped:      1,
			expectedUntypedLen: 0,
		},
		{
			name: "websocket route has no type to resolve",
			project: &models.Project{Modules: []models.Module{{
				Name:   "alerts",
				Routes: []models.Route{{Method: "GET", Path: "/live", HandlerName: "open", WebSocket: true}},
			}}},
			expectedModules: 1,
			expectedRoutes:  1,
			expectedTyped:   1,
		},
		{
			name: "mixed typed and untyped",
			project: &models.Project{
				Modules: []models.Module{
					{
						Name: "api",
						Routes: []models.Route{
							{
								Method:      "GET",
								Path:        "/users",
								HandlerName: "listUsers",
								Response: &models.TypeInfo{
									Name:   "UserList",
									Fields: []models.FieldInfo{{Name: "Users", Shape: sliceOf(named("User"))}},
								},
							},
							{
								Method:      "DELETE",
								Path:        "/users/:id",
								HandlerName: "deleteUser",
								// No request or response types
							},
						},
					},
				},
			},
			expectedModules:    1,
			expectedRoutes:     2,
			expectedTyped:      1,
			expectedUntypedLen: 1,
		},
		{
			// server.Result[[]string]: no component name, but the generator still
			// documents data as an array of strings — so the route is typed and
			// must not trip the untyped warning (or --strict).
			name: "primitive slice response is typed",
			project: &models.Project{
				Modules: []models.Module{
					{
						Name: "api",
						Routes: []models.Route{
							{
								Method:      "GET",
								Path:        "/tags",
								HandlerName: "listTags",
								Response: &models.TypeInfo{
									Shape: &models.TypeShape{Kind: models.ShapeSlice, Elem: ptrTo(prim("string"))},
								},
							},
						},
					},
				},
			},
			expectedModules:    1,
			expectedRoutes:     1,
			expectedTyped:      1,
			expectedUntypedLen: 0,
		},
		{
			// server.Result[[]Status] where `type Status string` is a local named
			// scalar: the analyzer clears the Name (no component resolves) but keeps
			// the slice Shape, and the generator emits items: {type: object}. That is
			// the untyped fallback in an array wrapper, so the route must still be
			// reported untyped — same as the non-slice server.Result[Status].
			name: "named-scalar slice element is untyped",
			project: &models.Project{
				Modules: []models.Module{
					{
						Name: "api",
						Routes: []models.Route{
							{
								Method:      "GET",
								Path:        "/statuses",
								HandlerName: "listStatuses",
								Response: &models.TypeInfo{
									Shape: &models.TypeShape{Kind: models.ShapeSlice, Elem: ptrTo(named("Status"))},
								},
							},
						},
					},
				},
			},
			expectedModules:    1,
			expectedRoutes:     1,
			expectedTyped:      0,
			expectedUntypedLen: 1,
		},
		{
			// Non-slice payloads, in lockstep with responsePayloadSchema: a
			// well-known type keeps its name and a builtin (pointer shed) is typed
			// from its shape, so both count as typed. A payload whose name the
			// analyzer cleared because it resolves to no component
			// (decimal.Decimal, alone or as a slice element) is the untyped object
			// fallback and must be reported untyped.
			name: "non-slice well-known and builtin typed, unresolvable untyped",
			project: &models.Project{
				Modules: []models.Module{
					{
						Name: "api",
						Routes: []models.Route{
							{Method: "GET", Path: "/raw", HandlerName: "raw", Response: &models.TypeInfo{
								Name: "RawMessage", Package: "json", Shape: ptrTo(ptrOf(named("json.RawMessage"))),
							}},
							{Method: "GET", Path: "/count", HandlerName: "count", Response: &models.TypeInfo{
								Shape: ptrTo(prim("int64")),
							}},
							{Method: "GET", Path: "/name", HandlerName: "name", Response: &models.TypeInfo{
								Shape: ptrTo(ptrOf(prim("string"))),
							}},
							{Method: "GET", Path: "/anything", HandlerName: "anything", Response: &models.TypeInfo{
								Shape: ptrTo(prim("interface{}")),
							}},
							{Method: "GET", Path: "/price", HandlerName: "price", Response: &models.TypeInfo{
								Shape: ptrTo(named("decimal.Decimal")),
							}},
							{Method: "GET", Path: "/prices", HandlerName: "prices", Response: &models.TypeInfo{
								Shape: &models.TypeShape{Kind: models.ShapeSlice, Elem: ptrTo(named("decimal.Decimal"))},
							}},
						},
					},
				},
			},
			expectedModules:    1,
			expectedRoutes:     6,
			expectedTyped:      4,
			expectedUntypedLen: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stats := calculateProjectStats(tt.project)

			if stats.ModuleCount != tt.expectedModules {
				t.Errorf("Expected %d modules, got %d", tt.expectedModules, stats.ModuleCount)
			}
			if stats.RouteCount != tt.expectedRoutes {
				t.Errorf("Expected %d routes, got %d", tt.expectedRoutes, stats.RouteCount)
			}
			if stats.TypedRoutes != tt.expectedTyped {
				t.Errorf("Expected %d typed routes, got %d", tt.expectedTyped, stats.TypedRoutes)
			}
			if len(stats.UntypedRoutes) != tt.expectedUntypedLen {
				t.Errorf("Expected %d untyped routes, got %d", tt.expectedUntypedLen, len(stats.UntypedRoutes))
			}
		})
	}
}

func TestDisplayProjectStats(t *testing.T) {
	// This is primarily a display function - test that it doesn't panic
	tests := []struct {
		name    string
		stats   ProjectStats
		verbose bool
	}{
		{
			name: "empty stats",
			stats: ProjectStats{
				ModuleCount: 0,
				RouteCount:  0,
			},
			verbose: false,
		},
		{
			name: "with routes",
			stats: ProjectStats{
				ModuleCount:         2,
				RouteCount:          10,
				TypedRoutes:         8,
				TypedRequestRoutes:  7,
				TypedResponseRoutes: 8,
				UntypedRoutes:       []string{"handler1", "handler2"},
			},
			verbose: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			// Should not panic
			displayProjectStats(tt.stats, tt.verbose)
		})
	}
}
