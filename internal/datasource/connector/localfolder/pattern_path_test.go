package localfolder

import "testing"

func TestMatchPatternSupportsRelativePath(t *testing.T) {
	c := config{excludePatterns: []string{"docs/*.docx", "*.draft.*"}}
	if !c.matchPattern("docs/a.docx", "a.docx") {
		t.Fatalf("docs/a.docx should match docs/*.docx")
	}
	if c.matchPattern("other/a.docx", "a.docx") {
		t.Fatalf("other/a.docx must not match docs/*.docx")
	}
	if !c.matchPattern("notes/x.draft.md", "x.draft.md") {
		t.Fatalf("basename pattern should still match")
	}
}

func TestPatternFiltersNormalizeWindowsEscapedWildcard(t *testing.T) {
	filters, err := patternFilters("synthesis\\*.md")
	if err != nil {
		t.Fatalf("patternFilters: %v", err)
	}
	if len(filters) != 1 || filters[0] != "synthesis/*.md" {
		t.Fatalf("filters = %#v, want [synthesis/*.md]", filters)
	}
	c := config{excludePatterns: filters}
	if !c.matchPattern("synthesis/a.md", "a.md") {
		t.Fatalf("synthesis/a.md should match normalized pattern")
	}
	if c.matchPattern("a.md", "a.md") {
		t.Fatalf("root a.md must not match synthesis/*.md")
	}
}

func TestExcludeFolderNameMatchesAtAnyDepth(t *testing.T) {
	c := config{excludeFolders: []string{"三方系统参考资料"}}
	if !c.ignoreDir("G-工银投资/1.【产品功能需求】/三方系统参考资料") {
		t.Fatalf("a bare folder name must match a nested directory")
	}
	if c.ignoreDir("G-工银投资/1.【产品功能需求】/其它参考资料") {
		t.Fatalf("a bare folder name must not match a different directory")
	}
}

func TestExcludeFolderRelativePathStaysAnchored(t *testing.T) {
	c := config{excludeFolders: []string{"个人学习笔记/OpenClaw学习"}}
	if !c.ignoreDir("个人学习笔记/OpenClaw学习") {
		t.Fatalf("a relative folder path must match at that path")
	}
	if c.ignoreDir("其它/个人学习笔记/OpenClaw学习") {
		t.Fatalf("a relative folder path must stay anchored to the root")
	}
}
