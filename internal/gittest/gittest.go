// Package gittest は、テストが開発者のグローバルな Git 設定に左右されないようにする。
package gittest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Main は、core.excludesFile を空のファイルに向けた専用のグローバル設定を
// GIT_CONFIG_GLOBAL に設定してから、パッケージのテストを実行する。Avi は
// 未追跡ファイルの一覧で利用者のグローバル設定を尊重するので、開発者の
// グローバルな ignore がテストの結果を変えないようにする。各テストは
// t.Setenv で上書きできる。TestMain から呼ぶ。
func Main(m *testing.M) {
	dir, err := isolateGlobalConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolate Git configuration:", err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func isolateGlobalConfig() (string, error) {
	dir, err := os.MkdirTemp("", "git-test-config-")
	if err != nil {
		return "", err
	}
	// TMPDIR が相対パスでも、別の作業ディレクトリで動く Git がこの設定を読める
	// よう、絶対パスにする。
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", errors.Join(err, os.RemoveAll(dir))
	}
	dir = abs
	excludes := filepath.Join(dir, "ignore")
	config := filepath.Join(dir, "config")
	err = os.WriteFile(excludes, nil, 0o600)
	if err == nil {
		// パスに引用符やバックスラッシュがあっても正しい設定になるよう、
		// 設定ファイルは Git に書かせる。
		cmd := exec.Command("git", "config", "--file", config, "core.excludesFile", excludes)
		if output, runErr := cmd.CombinedOutput(); runErr != nil {
			err = fmt.Errorf("write Git configuration: %w: %s", runErr, output)
		}
	}
	if err == nil {
		err = os.Setenv("GIT_CONFIG_GLOBAL", config)
	}
	if err != nil {
		return "", errors.Join(err, os.RemoveAll(dir))
	}
	return dir, nil
}
