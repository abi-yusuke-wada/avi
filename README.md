# Avi

Avi は、ABI 社内向けのコーディングエージェント実行基盤です。WSL 上でローカル Git リポジトリの指定コミットをジョブ専用の一時ディレクトリにチェックアウトし、Codex CLI を `workspace-write` サンドボックスで起動します。Avi が指定されたテストを実行し、レビュー用のパッチと実行結果を保存します。元の作業ツリーへの反映はレビュー後に人が行います。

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

`--` 以降にはテストのコマンドと引数を指定します。Avi は一時チェックアウトを作業ディレクトリにして、指定コマンドを WSL のユーザー権限で実行します。ジョブの成功・失敗・時間切れ・中断時には、取得できた成果物を残して一時チェックアウトを削除します。上の例のように手動で作成した入力リポジトリは、パッチのレビューにも使えます。

Avi 自体の Go テストは `make test` で実行できます。

## Avi の開発で使うサンドボックス

Avi のディレクトリで新しいセッションを起動すると、Claude Code は [`.claude/settings.json`](.claude/settings.json) を読み込みます。Codex CLI ではこのディレクトリを信頼済みプロジェクトとして開き、`avi-dev` 権限プロファイルを使います。設定は [`.codex/config.toml`](.codex/config.toml) にあります。

両方の設定で、`.env`、`.env.*`、`*.env`、`secrets/`、`.secrets/`、クラウド認証ディレクトリや秘密鍵ファイルへの読み取りを制限します。開発用のシークレットは Git の追跡対象外の `secrets/` にまとめられます。WSL では再帰パターンの対象はコマンド起動時に決まり、Codex の再帰走査は深さ 8 までです。

ローカル開発では `git add`、`git commit`、ブランチ作成をサンドボックス内で実行できます。

開発シェルには Claude Code のサンドボックスに必要な Bubblewrap と socat も含まれます。Nix が取り込むソースは `nix/` ディレクトリです。`.envrc` を変更したチェックアウトでは `direnv allow` で読み込みを再許可します。
