# Avi

Avi は、ABI 社内向けのコーディングエージェント実行基盤です。対話モードでは、VM での変更を WSL の作業ツリーに反映しながら Claude Code と作業できます。単発ジョブ（`avi run`）では、ローカル Git リポジトリの指定コミットを一時ディレクトリにチェックアウトし、Codex CLI を `workspace-write` サンドボックスで起動します。Avi が指定されたテストを実行し、レビュー用のパッチと実行結果を保存します。単発ジョブの成果を元の作業ツリーに取り込むのは人がレビューした後です。

## Claude Code と対話する

WSL2 の開発シェルで、ネイティブ Linux 版の Claude Code 2.1.248 以降を `PATH` に置き、Avi と VM イメージをビルドします。

```sh
make build vm
```

作業したい Git リポジトリで、ビルドした `bin/avi` を実行します。Avi は起動時にホスト側の Claude Code で認証を確認し、必要ならログインを案内します。認証後に表示される `avi>` に最初のメッセージを入力すると、NixOS VM が起動して Claude Code の画面に切り替わります。同じ会話では VM を使い続け、終了時に破棄します。

VM は KVM によるハードウェア仮想化を優先し、KVM を初期化できない環境では TCG を使います。起動時に表示される成果物ディレクトリの `run.log` には、KVM で仮想 CPU を起動すると `kvm_init_vcpu`、TCG に切り替わると `falling back to tcg` が記録されます。

既定は Claude サブスクリプションです。初回は Avi 用のホストプロファイルでログインし、次回以降もそのプロファイルを使います。API キーで実行する場合は、呼び出し元の環境に `ANTHROPIC_API_KEY` を用意し、`avi --auth api-key` を実行します。Avi は起動時にキーの設定を確認し、Claude Code が初回利用時にキーの使用を確認します。

Claude Code はホストの Bubblewrap 内で動き、ファイル操作やコマンド実行は Avi の VM ツールに渡ります。認証情報やホストのホームは VM に渡しません。Git が追跡する作業中のファイルと無視対象外の新規ファイルを VM の初期状態にし、認証情報用のパスを除外します。VM ではその内容を基準に新しい Git リポジトリを作ります。

リポジトリ直下に `flake.nix` があれば、VM 内のコマンドはその開発シェルで実行されます。Avi 自体を対象にする場合は `avi --flake nix` で `nix/` の flake を指定します。チャット中も `nix shell nixpkgs#jq --command jq --version` などでツールを追加できます。ゲストからの外部通信は、ホストが中継する公開 IPv4 アドレスへの HTTPS に限ります。

VM のツールでコマンドを実行するたびに、Avi は完了した追加・編集・削除を手元の作業ツリーへ反映します。VS Code などで未ステージの差分を確認し、そのまま同じチャットで修正を頼めます。ステージングとコミットは利用者が行います。

手元でも同じファイルを編集・削除していた場合は、そのファイルの反映と次の VM コマンドを保留します。チャットに表示される成果物 `review-*.diff` を手元で開くと、承認前に手元版から VM 版への差分を読めます。バイナリなどテキストで比較できない内容は SHA-256 で示します。パスごとに、手元と VM のどちらの版を採用するか指示してください。確認後に内容が変わった場合は、新しい差分を確認してから選び直します。手元版を選ぶと、その内容を作業ツリーに残し、作業中の VM は従来の内容を保持します。

ホストのツールが自動で実行するファイルは、手元で編集していなくても、VM での変更を自動では反映しません。対象は `.envrc`、`*.nix`、`flake.lock`、`.mcp.json`、`.claude/`・`.codex/`・`.vscode/`・`.devcontainer/` などの設定、`.husky/` などの Git フックです。たとえば direnv は `flake.nix` が変わると開発シェルを評価し直すため、VM の変更がそのままホストで実行されてしまいます。これらのファイルは競合と同じ手順で保留されるので、内容を確認してから VM 版を採用するか指示してください。

作業の区切りでは、Claude が関連するテストを指定し、Avi が手元の作業ツリーのコピーを VM 内の一時ディレクトリで検証します。手元で関数名を変更して VM のテストが失敗した場合も、結果を見ながら同じチャットで次の修正を指示できます。

終了時に `changes.patch` を保存します。基準は VM が受け取った作業ツリーなので、パッチには会話中に加えた差分が入ります。`commands.log` にはテストを含む VM コマンドの出力、`run.log` には VM の起動ログが入ります。保存先は起動時に表示され、`--out` で指定できます。VM コマンドの実行中にセッションを終了した場合は、その時点までに取得できた成果物が残ります。

## サンプルを1コマンドで実行する

WSL の Linux シェルで、Nix、シェルに設定済みの direnv、認証済みで `PATH` にある `codex` を使います。Go、Git、GNU Make は Nix の開発シェルに含まれます。Avi のディレクトリで `.envrc` を確認し、初回に許可します。

```sh
direnv allow
```

許可した後は、ディレクトリに入ると Nix 開発環境が読み込まれます。デモを実行します。

```sh
make demo
```

direnv を経由せず Nix から直接実行する場合は、次のコマンドで同じデモを実行できます。

```sh
nix --extra-experimental-features 'nix-command flakes' develop path:./nix -c make demo
```

デモは機密を含まないサンプルリポジトリを一時ディレクトリに作成します。注文額がちょうど 5,000 セントの場合の送料を修正し、しきい値前後の値を確認するテストを新規ファイルに追加するよう Codex に依頼します。続いて Avi が `sh ./test.sh` を実行します。

成果物は実行時に表示される `avi-demo.*/artifacts` ディレクトリに保存されます。保存先を指定する場合は、まだ存在しないディレクトリを `OUT` に渡します。

```sh
make demo OUT=./artifacts/shipping-fix
```

| ファイル | 内容 |
| --- | --- |
| `changes.patch` | 指定コミットからの差分。Git の追跡対象となる新規ファイルも含みます。 |
| `test.log` | Avi が起動したテストの標準出力と標準エラー。 |
| `run.log` | Avi とエージェントの実行ログ。 |
| `result.json` | ジョブの結果と各処理の終了状況。 |

## コミットとテストを指定する

開発環境で Avi にローカル Git リポジトリとコミットを指定できます。direnv を使わない場合は `nix --extra-experimental-features 'nix-command flakes' develop path:./nix` で開発シェルに入ります。以下は同じサンプルを実行する例です。

```sh
make build

sample_parent=$(mktemp -d)
base=$(sh examples/create-sample.sh "$sample_parent/shipping")
./bin/avi run \
  --repo "$sample_parent/shipping" \
  --commit "$base" \
  --prompt 'Fix the shipping fee for orders totaling exactly 5000 cents.' \
  --timeout 5m \
  --out ./artifacts/shipping-fix \
  -- sh ./test.sh
```

`--` 以降にはテストのコマンドと引数を指定します。テストのファイルはエージェントが編集できるため、Avi は指定コマンドを Bubblewrap（`bwrap`）のサンドボックス内で実行します。作業ディレクトリは一時チェックアウトです。呼び出し元から引き継ぐ環境変数は `PATH` とロケール設定に限定します。サンドボックス内ではネットワークを使えず、書き込めるのはチェックアウトと一時領域（`HOME` と `TMPDIR` は `/tmp`）だけです。`/usr`、`/etc`、`/nix` などのシステム領域は読み取り専用で、ホームディレクトリ、`/run`、`/mnt` は見えません。ホーム配下にインストールしたツールや、依存関係のダウンロードが必要なテストは、そのままでは動きません。テストからはジョブ専用の Git ディレクトリを読み取り専用で参照でき、`git rev-parse HEAD` で指定コミットを確認できます。ジョブの成功・失敗・時間切れ・中断時には、取得できた成果物を残して一時チェックアウトを削除します。上の例のように手動で作成した入力リポジトリは、パッチのレビューにも使えます。

Avi 自体の Go テストは `make test` で実行できます。

## Avi の開発で使うサンドボックス

Avi のディレクトリで新しいセッションを起動すると、Claude Code は [`.claude/settings.json`](.claude/settings.json) を読み込みます。Codex CLI ではこのディレクトリを信頼済みプロジェクトとして開き、`avi-dev` 権限プロファイルを使います。設定は [`.codex/config.toml`](.codex/config.toml) にあります。

両方の設定で、`.env`、`.env.*`、`*.env`、`secrets/`、`.secrets/`、クラウド認証ディレクトリや秘密鍵ファイルへの読み取りを制限します。開発用のシークレットは Git の追跡対象外の `secrets/` にまとめられます。WSL では再帰パターンの対象はコマンド起動時に決まり、Codex の再帰走査は深さ 8 までです。

ローカル開発では `git add`、`git commit`、ブランチ作成をサンドボックス内で実行できます。

`make codex-dev` を初めて使う前に、WSL の開発シェルで Avi のリポジトリルートに移動し、`pwd -P` で絶対パスを確認します。Codex のユーザー設定 `~/.codex/config.toml` で、そのパスを信頼済みに設定します。次の例の `/root/develop/avi` は、`pwd -P` で確認したパスに置き換えてください。

```toml
[projects."/root/develop/avi"]
trust_level = "trusted"
```

このチェックアウトが未信頼の場合、Codex はリポジトリの `.codex/config.toml` を読み込まないため、`.env` や `secrets/` の読み取り制限を含む `avi-dev` のファイル・ネットワーク制限は適用されません。

push 済みのブランチから GitHub 連携で PR を作成する場合は、信頼済みにしたリポジトリルートで `make codex-dev` を実行します。GitHub 連携に接続した状態で PR 作成を依頼し、MCP ツールの確認が表示されたら今回のみの承認を選びます。

開発シェルには Claude Code のサンドボックスに必要な Bubblewrap と socat も含まれます。Nix が取り込むソースは `nix/` ディレクトリです。`.envrc` を変更したチェックアウトでは `direnv allow` で読み込みを再許可します。
