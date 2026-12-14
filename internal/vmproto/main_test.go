package vmproto

import (
	"testing"

	"avi/internal/gittest"
)

// TestMain は、テストが開発者のグローバルな Git 設定に左右されないようにする。
// ワーカーのスナップショットは、未追跡ファイルの一覧で利用者のグローバル設定を
// 尊重するので、開発者のグローバルな ignore が受領のテストを変えないようにする。
func TestMain(m *testing.M) {
	gittest.Main(m)
}
