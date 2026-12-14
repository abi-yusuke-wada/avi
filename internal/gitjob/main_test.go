package gitjob

import (
	"testing"

	"avi/internal/gittest"
)

// TestMain は、テストが開発者のグローバルな Git 設定に左右されないようにする。
// gitjob は未追跡ファイルの一覧で利用者のグローバル設定を尊重する。
func TestMain(m *testing.M) {
	gittest.Main(m)
}
