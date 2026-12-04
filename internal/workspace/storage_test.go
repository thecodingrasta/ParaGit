package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	testfixture "paragit/internal/testutil"
)

func sharingFixture(t *testing.T) (*Engine, string, string) {
	t.Helper()
	repository := testfixture.NewRepository(t)
	repository.Write("A/A.csproj", "<Project Sdk=\"Microsoft.NET.Sdk\"><PropertyGroup><TargetFramework>net11.0</TargetFramework></PropertyGroup></Project>\n")
	repository.Write("A/Source.cs", "class Source {}\n")
	repository.Write(".gitignore", "packages/\n")
	repository.Commit("base")
	engine, err := New(context.Background(), repository.Path, filepath.Join(repository.Parent, "lanes"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := engine.Create(context.Background(), "daily", CreateOptions{AllowTempRoot: true, All: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(repository.Parent, "package-cache")
	if err = os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(cache, "preserve.txt"), []byte("shared content"), 0600); err != nil {
		t.Fatal(err)
	}
	return engine, created.Workspace.Path, cache
}

func TestExplicitShareAndDestroyNeverDeleteDependencyTarget(t *testing.T) {
	engine, lane, cache := sharingFixture(t)
	_, err := engine.Share(context.Background(), "daily", "packages", cache, "test-lock-and-runtime-identity", true, false)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(lane, "packages"))
	if err != nil {
		t.Fatal(err)
	}
	if _, linkErr := os.Readlink(filepath.Join(lane, "packages")); linkErr != nil || info.IsDir() {
		t.Fatal("dependency tree was copied instead of linked")
	}
	if _, err = engine.Destroy(context.Background(), "daily", false, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cache, "preserve.txt"))
	if err != nil || string(data) != "shared content" {
		t.Fatalf("shared target changed: %q, %v", data, err)
	}
}

func TestSharedDependencyInputDriftIsVisible(t *testing.T) {
	engine, lane, cache := sharingFixture(t)
	if _, err := engine.Share(context.Background(), "daily", "packages", cache, "test-environment", true, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lane, "A", "A.csproj"), []byte("<Project Sdk=\"Changed\"/>\n"), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := engine.Status(context.Background(), "daily")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(report.Warnings, "\n"), "dependency impact could not be determined") {
		t.Fatal("dependency compatibility drift was hidden")
	}
}

func TestLegacySourceRegistrationDoesNotChangeSharedDependencyInputs(t *testing.T) {
	repository := testfixture.NewRepository(t)
	const before = `<Project xmlns="http://schemas.microsoft.com/developer/msbuild/2003">
<PropertyGroup><TargetFrameworkVersion>v4.8</TargetFrameworkVersion></PropertyGroup>
<ItemGroup><Compile Include="Source.cs" /></ItemGroup>
</Project>`
	repository.Write("A/A.csproj", before)
	repository.Write("A/Source.cs", "class Source {}\n")
	repository.Write("A/packages.config", "<packages />")
	repository.Commit("legacy project")
	engine, err := New(t.Context(), repository.Path, filepath.Join(repository.Parent, "lanes"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := engine.Create(t.Context(), "legacy", CreateOptions{AllowTempRoot: true, All: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(repository.Parent, "cache")
	if err = os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = engine.Share(t.Context(), "legacy", "packages", cache, "fixture", true, false); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(report.Workspace.Path, "A", "A.csproj")
	sourceOnly := strings.Replace(before, `<Compile Include="Source.cs" />`, `<!-- source registration --><Compile Include="Utilities\Renamed.cs" /><Compile Include="Extra.cs" />`, 1)
	if err = os.WriteFile(project, []byte(sourceOnly), 0600); err != nil {
		t.Fatal(err)
	}
	if warnings, warnErr := engine.SharedWarnings(t.Context(), "legacy"); warnErr != nil || len(warnings) != 0 {
		t.Fatalf("source registrations must not affect the mapping: %v %v", warnings, warnErr)
	}
	if err = os.WriteFile(project, []byte(strings.Replace(sourceOnly, "v4.8", "v4.7.2", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if warnings, warnErr := engine.SharedWarnings(t.Context(), "legacy"); warnErr != nil || !strings.Contains(strings.Join(warnings, "\n"), "A/A.csproj") {
		t.Fatalf("the changed target framework must be reported: %v %v", warnings, warnErr)
	}
}

func TestLegacyDependencyProjectionRefusesDecodedMSBuildExpressions(t *testing.T) {
	for _, item := range []string{
		`<PackageReference Include="&#64;(Compile->'%(Filename)')" Version="1.0" />`,
		`<PackageReference Include="package" Version="1.0"><PrivateAssets>&#64;( Compile )</PrivateAssets></PackageReference>`,
		`<PackageReference Include="package" Version="$([System.String]::Copy('1.0'))" />`,
		`<EmbeddedResource Include="%(Compile.Filename).resx" />`,
	} {
		project := `<Project xmlns="http://schemas.microsoft.com/developer/msbuild/2003"><ItemGroup><Compile Include="Source.cs" />` + item + `</ItemGroup></Project>`
		if _, safe := legacyProjectFingerprint([]byte(project)); safe {
			t.Fatalf("evaluated dependency input was treated as statically safe: %s", item)
		}
	}
	base := `<Project xmlns="http://schemas.microsoft.com/developer/msbuild/2003"><ItemGroup><Compile Include="Properties\Resources.Designer.cs"><AutoGen>True</AutoGen><DependentUpon>Resources.resx</DependentUpon></Compile></ItemGroup></Project>`
	withExtra := `<Project xmlns="http://schemas.microsoft.com/developer/msbuild/2003"><ItemGroup><Compile Include="Properties\Resources.Designer.cs"><AutoGen>True</AutoGen><DependentUpon>Resources.resx</DependentUpon></Compile><Compile Include="Extra.cs" /></ItemGroup></Project>`
	f1, ok1 := legacyProjectFingerprint([]byte(base))
	f2, ok2 := legacyProjectFingerprint([]byte(withExtra))
	if !ok1 || !ok2 || f1 != f2 {
		t.Fatalf("Designer.cs metadata broke fingerprint stability: ok=(%v,%v) f=(%q,%q)", ok1, ok2, f1, f2)
	}
}

func TestShareDryRunDoesNotWriteMetadataOrCreateLink(t *testing.T) {
	engine, lane, cache := sharingFixture(t)
	manifest := filepath.Join(lane, ".paragit", "manifest.json")
	before, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = engine.Share(context.Background(), "daily", "packages", cache, "test-environment", true, true); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("dry-run changed metadata")
	}
	if _, err = os.Lstat(filepath.Join(lane, "packages")); !os.IsNotExist(err) {
		t.Fatal("dry-run created a dependency link")
	}
}

func TestShareRejectsSourceOverlapAndMissingConsent(t *testing.T) {
	engine, _, cache := sharingFixture(t)
	if _, err := engine.Share(context.Background(), "daily", "A", cache, "test", true, false); err == nil {
		t.Fatal("source-overlapping mapping was accepted")
	}
	if _, err := engine.Share(context.Background(), "daily", "packages", cache, "test", false, false); err == nil {
		t.Fatal("writable sharing did not require consent")
	}
}
