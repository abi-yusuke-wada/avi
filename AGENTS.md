# Avi の開発ガイド

- このプロジェクトのコードコメント、PR のコメント、Markdown ドキュメントは日本語で書きます。
- Avi には、WSL 上の対話モード（`avi`）と単発ジョブ（`avi run`）があります。AWS では `infra/` の本番環境を用意していますが、Avi を AWS 上で動かす実装はまだありません。AWS 上での実行は、実エージェントによるデモを確認してから扱います。
- Go、Git、GNU Make は Nix の開発シェルから使います。`.envrc` を確認して `direnv allow` で読み込むか、`nix --extra-experimental-features 'nix-command flakes' develop path:./nix` を実行します。ツールチェーンは `nix/` の flake で管理します。Avi と VM イメージは `make build vm` でビルドします。Avi 自体を対話モードで開発するときは `avi --flake nix` を使います。
- 単発ジョブ（`avi run`）では、指定コミットをジョブ専用の一時ディレクトリにチェックアウトし、Codex CLI を `workspace-write` サンドボックスで起動します。Git ディレクトリはチェックアウトの外に置きます。Avi は同じチェックアウトで指定のテストを Bubblewrap のサンドボックス内で実行し、成果物を保存してから一時ディレクトリを削除します。元のリポジトリへの反映は人のレビュー後に行います。
- 対話モードでは、VM のコマンドが完了するたびに、競合のない変更を手元の作業ツリーへ反映します。Avi は手元の Git インデックスを変更せず、競合時は同じチャットで利用者の指示を待ちます。
- 信頼境界: VM とエージェントが作った内容は信頼しません。エージェントのコードやテストを、ホストでサンドボックスなしに実行しないでください。ホストのツールが自動で実行するファイル（`.envrc`、`*.nix`、`flake.lock`、`.claude/`、`.vscode/`、Git フックの設定など）は、自動で反映せず、利用者の確認を必須にします。固定の対象は `gitjob.RequiresHostReview` で管理します。手元の `.envrc` が読み込むファイルも確認対象とし、依存先を特定できない場合は作業ツリー全体の変更を確認します。
- PR 作成を依頼されたエージェントは、作業ブランチに push し、PR を作成して URL を返します。PR のマージ、自動マージの有効化、マージキューへの登録、ベースブランチへの直接反映は人が行います。
- Go の変更には `gofmt` を適用し、開発環境で `make test` と `go vet ./cmd/... ./internal/...` を実行します。CI でも同じ項目を確認します。テストは Linux の `/proc` と Bubblewrap を使います。実エージェントの動作確認は `make demo` で機密を含まないサンプルを実行し、`changes.patch` と `test.log` を確認します。
- Avi 自体を開発するローカルのエージェントには、`.codex/config.toml` と `.claude/settings.json` の読み取り制限を使います。サンドボックスを検証するときはダミーのファイルを使います。
- AWS のインフラは `infra/` に OpenTofu の HCL で書きます。環境は本番の1つだけで、`infra/` 直下をそのままルートモジュールにしています。OpenTofu は Nix の開発シェルに含まれます。変更後は `make infra-check` で `fmt`・`validate` を確認します。
