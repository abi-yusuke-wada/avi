package gitjob

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain は、テストが開発者のグローバルな Git 設定に左右されないようにする。
// gitjob は未追跡ファイルの一覧で利用者のグローバル設定を尊重するので、
// core.excludesFile を空のファイルに向けた専用の設定を使う。各テストは
// t.Setenv で上書きできる。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gitjob-test-config-")
	if err == nil {
		excludes := filepath.Join(dir, "ignore")
		config := filepath.Join(dir, "config")
		err = errors.Join(
			os.WriteFile(excludes, nil, 0o600),
			os.WriteFile(config, []byte("[core]\n\texcludesFile = "+excludes+"\n"), 0o600),
			os.Setenv("GIT_CONFIG_GLOBAL", config),
		)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate Git configuration:", err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
