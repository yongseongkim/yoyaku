package interpreter

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInterpreterBoundaryForbidsTransportAndSimulatorDependencies는 AGENTS.md와 SPEC.md의
// 핵심 경계(통역기 내부는 순수 상태 머신·텍스트 스트림에 머무르며 전화 I/O, HTTP, 모의 매장,
// 예약 요약기 등 바깥 계층에 의존하지 않음)를 빌드·테스트 단계에서 기계적으로 강제한다.
func TestInterpreterBoundaryForbidsTransportAndSimulatorDependencies(t *testing.T) {
	forbiddenImports := []string{
		"net/http",
		"yoyaku/internal/app",
		"yoyaku/internal/cli",
		"yoyaku/internal/model",
		"yoyaku/internal/pcm",
		"yoyaku/internal/phonebridge",
		"yoyaku/internal/speech",
		"yoyaku/internal/worker",
	}
	forbiddenTokens := []string{
		"MockShopPeer",
		"ShopReply",
		"ReservationSummary",
		"ReservationTracker",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		src, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			for _, bad := range forbiddenImports {
				if path == bad || strings.HasPrefix(path, bad+"/") {
					t.Errorf("%s imports forbidden package %q (internal/interpreter must stay isolated from transport/simulators)", name, path)
				}
			}
		}
		body := string(src)
		for _, tok := range forbiddenTokens {
			if strings.Contains(body, tok) {
				t.Errorf("%s references forbidden out-of-scope symbol %q", name, tok)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no production Go files found in internal/interpreter")
	}
}
