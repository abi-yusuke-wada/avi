# Avi の開発ガイド

- 新しい作業を始める際は、`main` を起点に作業ブランチを作成し、そのブランチに切り替えてから作業を開始します。
- 初回の開発範囲は WSL 上での単発ジョブです。AWS への移行は実エージェントによるデモを確認してから扱います。
- Go、Git、GNU Make は Nix の開発シェルから使います。`.envrc` を確認して `direnv allow` で読み込むか、`nix --extra-experimental-features 'nix-command flakes' develop path:./nix` を実行します。ツールチェーンは `nix/` の flake で管理します。
- Avi は指定コミットをジョブ専用の一時ディレクトリにチェックアウトし、Codex CLI を `workspace-write` サンドボックスで起動します。Avi が同じチェックアウトで指定のテストを実行し、成果物を保存してから一時ディレクトリを削除します。元のリポジトリへの反映は人のレビュー後に行います。
- Go の変更は `gofmt` を適用し、開発環境で `make test` を実行します。実エージェントの動作確認は `make demo` で機密を含まないサンプルを実行し、`changes.patch` と `test.log` を確認します。
- Avi 自体を開発するローカルのエージェントには、`.codex/config.toml` と `.claude/settings.json` の読み取り制限を使います。サンドボックスを検証するときはダミーのファイルを使います。
