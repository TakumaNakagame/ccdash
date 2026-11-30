# 0012 — セッションのファイルを右ペインで開く

- Date: 2026-11-30
- Status: Accepted（2026-11-30、kameneko。下の「決めたこと」）

## 背景

- 作業セッションが `reports/` に Markdown の下書きを書くたびに、`code` で開くのが手間。全文を標準出力に流すのも読みにくい
- 欲しいのは、ccdash 上でセッションの横にファイルを開くこと。開き方は 2 通り
  1. エージェントが MCP で開く（下書きを書き終えたら `open_file`）
  2. 人が、そのセッションの cwd 配下をツリーから選んで開く
- #790（チャット横のターミナル画面）は採らない（クローズ予定）。その代わり、main にもうある次の部品に乗る
  - `previewFile`（`web/app.js`）：Markdown は marked + DOMPurify、HTML は sandbox の iframe、txt はそのまま。大きく開く表示と、右サイドバー表示（`#side`、`ccdash.previewMode`）を切り替えられる
  - `GET /hub/file`（`internal/server/sentfiles.go`）：transcript に記録されたパスだけを返す。Write / Edit したもの、または SendUserFile したもの
  - 右に寄せて出すペイン：`#taskpane`（やること）と `#kidspane`（子セッション）
  - `GET /hub/git/status|diff`：差分のレビュー

## 置き場

| 面 | 段階 | 理由 |
|---|---|---|
| ポータル（`ccdash web` と hub） | 1 | 同じコード。インストールしたアプリ（PWA）もこれで足りる |
| TUI | やらない | 右ペインは live 画面と transcript に使っていて狭い。Markdown の描画部品も無い（2026-11-30 に決定） |
| Android アプリ | 対象外 | 別リポジトリで、公開もしていない |

## 画面

- **出し方**：既存の `#side` を「ファイル」ペインに育てる
  - 幅が 1024px 以上なら右に寄せて出す。狭い画面では全面のシートにする
  - 右に出すペインは 1 つだけにする。ファイルを開いている間は、子セッションとやることのペインを隠す（`side-open` が今も勝つ作りに合わせる）
- **ペインの中身**：上から順に並べる
  - バー：ファイル名、cwd からの相対パス、更新時刻、「自動更新中」の印
  - ボタン：「ツリー」「差分」「パスをチャットに入れる」「ダウンロード」「大きく開く」
  - ツリー：ペインの左に畳める欄。フォルダは開いたときにだけ読む
    - `.git` と `node_modules` は畳んだまま出す
    - 開けないファイルは灰色にして、理由を tooltip に出す
  - 本文
- **表示**
  - Markdown：既存の marked + DOMPurify で描く。見出しに id を振り、目次と見出しへのジャンプに使う
  - コード・テキスト：行番号付きの `<pre>`。色付けは段階 2 で入れる（highlight.js を vendor に置く）
  - 画像：png / jpeg / gif / webp / avif はそのまま出す。SVG は今の決まりどおりダウンロード扱いにする
  - HTML：今の決まりどおり sandbox の iframe（`allow-scripts` のみ）
  - diff：git で変更のあるファイルには「差分」ボタンを出し、既存の diff ビューの該当ファイルへ飛ぶ。ツリーは「変更のあるファイルだけ」に切り替えられる（段階 2）
  - バイナリ・PDF：ダウンロードのカードだけ出す
- **自動再読み込み**：ペインが見えている間は 2 秒ごとに `If-Modified-Since` で問い合わせる。変わっていなければ 304 が返る
  - 変わったら描き直し、スクロール位置は近くの見出しか行で保つ。「更新されました」を一瞬出す
  - fsnotify は入れない。依存が増えるのと、hub 越しに通知を流す仕組みが要るため

## 端末側のルート（読み取り専用）

- `GET /hub/fs/list?session=&dir=<相対>`：`[{name, kind: dir|file|link, size, mtime, denied, changed}]` を返す。1 回に 2,000 件まで
- `GET /hub/fs/read?session=&path=<相対>`：本文を返す。Content-Type と CSP は `/hub/file` と同じ（画像だけ inline、ほかは `sandbox` を付ける）
- 基準のディレクトリは DB にあるセッションの cwd。リクエストから基準を変える手段は作らない

## 読める範囲の制限

- **cwd 配下だけ**：cwd を `EvalSymlinks` で解決した実パスを基準にする
  - 要求されたパスを `Clean` し、実パスに解決してから基準の配下かを調べる。`..` で出るもの、絶対パス、配下の外を指す symlink は 404 にする
  - 開いた後に差し替えられる隙（TOCTOU）は、`O_NOFOLLOW` で開き、開いた fd を `Stat` して確かめることで塞ぐ
- **cwd がホームや `/` そのものなら、ツリーは出さない**。ホーム全体が読めてしまうため。MCP で開いたファイルだけ見られる
- **開かないもの**（拒否リスト。ツリーには「denied」で出す）
  - ディレクトリ：`.git/`、`.ssh/`、`.aws/`、`.gnupg/`、`.claude-ent/`、`.kube/`、`.docker/`、`.config/gcloud/`
  - ディレクトリ（追加）：`.terraform/`
  - ファイル名：`.env*`（`.env.example` / `.env.sample` は許す）、`*.pem`、`*.key`、`*.p12`、`*.pfx`、`*.kdbx`、`id_rsa*`、`id_ed25519*`、`id_ecdsa*`、`.netrc`、`.npmrc`、`.pypirc`、`credentials*`、`secrets.*`、`*kubeconfig*`、`*.tfstate*`、`*.tfvars`
  - `.claude/`：丸ごとは拒否しない。CLAUDE.md や skills は読みたいため。`settings.local.json` と `*.local.*` だけ拒否する
  - 中身の確認：本文の先頭に `-----BEGIN … PRIVATE KEY-----` があるファイルも開かない
  - 拒否リストは Go の 1 か所（`internal/fileview`）に置き、テストで固定する
- **マスク**：テキストは返す前に `redact.String` を通す。ccdash の他の出力と揃える
- **サイズ上限**：テキスト・Markdown は 2 MB、画像は 10 MB。超えたら「大きすぎます」と出し、ダウンロードだけにする
- **待ち受け**：ポータルは今のまま 127.0.0.1 だけで待つ。新しく listen はしない
- **hub 越しの扱い**：hub の allowlist に足し、端末の設定 `file_view` で止められるようにする（下の「決めること 2」）。peer ルートと read token には入れない
- **レート制限**：既存の rate limiter に載せる。ツリーを連打しても SQLite には触らない

## MCP：`open_file`

```
open_file(path, line?, heading?, target?)
  path    : 呼んだセッションの cwd からの相対パス、または cwd 配下の絶対パス
  line    : 1 始まり。コード・テキストでその行へ飛び、行を強調する
  heading : Markdown の見出しの文字列。完全一致がなければ前方一致で飛ぶ
  target  : "self"（既定）| "parent"  … エージェントが状況で選ぶ
→ { shown_in: "A231", url: "<hub>/s/<id>?file=<rel>", path: "reports/x.md",
    kind: "md", size: 1234, note?: "ポータルを開いていないので、次に開いたときに出ます" }
```

- 誤りは理由付きで返す：cwd の外、拒否リスト、大きすぎる、見つからない、親がいない
- **どこに出すか**
  - `self` は、呼んだセッション自身のチャットに出す。呼び手は `set_status` と同じく `selfSession` で探す
  - `parent` は、`sessions.parent` の親のチャットに出す。子が下書きを書き、統括の画面に出す使い方を想定している
  - ほかのセッションは選べない。`tell_session` と同じ線引きにする
- **ファイルを読む基準は、呼んだ側の cwd**。親に出す場合も、読むのは子の cwd 配下に限る。記録は子の行に置く（下の「伝え方」）
- **`--read-only` でも出す**。中身を呼び手に返さず、画面を指すだけなので `set_status` と同じ扱いにする
- **伝え方**：ファイルを持つセッション（呼んだ側）自身の行に、JSON の列 `file_view`（path / line / heading / target / at）を ALTER で足す（`model.Session.View`）
  - 親の行には書かない。親が別のホストにいても、ホストをまたいで書き込む経路（peer ルート）が要らない
  - `self` なら、そのセッションのチャットが自分の行の `view_at` を見て開く
  - `parent` なら、親のチャットが子の行を見て開く。親のチャットは子セッションのペインのために、もう全ホストの行（`allSessions`）を読んでいる
  - 処理済みの印はブラウザごとに持つ
  - 行に載るのはパスと位置だけで、中身は載らない
  - チャットの中の `open_file` のツール呼び出しは「開く」カードとして描く。後から開き直すときに使う

## hub 構成（複数のホストを hub 経由で見る）

- **経路**：ファイルは、持っているホストの collector が読み、hub はそれを中継するだけにする
  - ブラウザ → hub の `/api/d/<device>/hub/fs/…` → トンネル（yamux）→ そのホストの `tunnelHandler` → `internal/fileview`
  - 今の `/hub/file` や `/hub/git/diff` と同じ道を通る。HA 構成で、トンネルを別のレプリカが持っている場合も `dc.transport` を通るので、そのまま動く
- **API とツールは同じ**：ローカルのポータルも hub も、`/api/d/<device>/hub/fs/…` の同じ形で読む。ローカルは device が `local` に固定されているだけ
  - ポータルの JS は、セッションの行の `_dev` を見て宛先を決める。ローカル用の分岐は作らない
  - `open_file` も同じツールで、ファイルを持つホストの collector だけに記録する（上の「伝え方」）
- **制限はファイルを持つホストの collector で掛ける**
  - cwd 配下に限ること、拒否リスト、サイズ上限、redact は、すべてそのホストの collector の中で掛ける
  - hub は中身を見ないし、パスの判定もしない。hub を信用しない前提で守る（トンネルの allowlist と同じ考え方）
  - 基準のディレクトリは、そのホストの DB にあるセッションの cwd だけ。リクエストはセッション ID と相対パスしか渡せない
  - ほかのホストの `ccdash mcp` からは読めない。`peerDeviceRoutes` には入れないので、`ccdh_` トークンで来た要求は hub で止まる
  - read token（`readTokenRoutes`）にも入れない
- **認証**
  - ブラウザ → hub：今と同じ（OIDC と許可したメールアドレス、署名付き Cookie、tailscale）
  - hub → device：今と同じ。hub は Cookie と Authorization を外して中継し、device 側は allowlist と設定 `file_view` を自分の設定で調べる
  - `file_view` は端末の設定なので、hub からは書き換えられない（設定の書き込みは allowlist の外にある）
- **中身が hub を通ることの扱い**
  - hub の中継（`ReverseProxy`、`FlushInterval: -1`）は本文をそのまま流し、ためない。hub.sqlite と k8s の Secret にも書かない
  - 応答には `Cache-Control: private, no-store` を付け、ブラウザにもキャッシュにも残さない。今の `/hub/file` は `max-age=3600` だが、ファイルビューアの応答は残さない
  - service worker は今もこの経路をキャッシュしない。そのままにする
  - パスは URL の query に入る。OTel の span（GET は `tracedGets` に入れたものだけ）と、アクセスログには入れない
  - hub と端末の間はトンネル（hub を https で出していれば TLS）を通る。経路の上で中身が平文で残ることはない
- **自動再読み込みは hub 越しでも動く**
  - 2 秒ごとの `If-Modified-Since` は、ただの GET なので hub をそのまま通る。変わっていなければ 304 で、本文は流れない
  - hub 越しのときは問い合わせを 3 秒ごとにし、タブが見えないときは止める
  - 押して知らせる形（WebSocket など）は、段階 3 でも足さない。304 のポーリングで足りるため

## 迷う点と案

### 1. 右ペインの出し方
- A．**既存の `#side` を育て、右に出すのは 1 枚だけにする（おすすめ）**。今ある部品と決まりに沿い、作業量が最も少ない
- B．右のペインをまとめ、「ファイル / 子セッション / やること」のタブにする。きれいだが、2 つのペインを作り直すことになる
- C．チャットとファイルを同じ場所で切り替える。幅が広い画面では見比べられないので、スマホだけの挙動にとどめる（A でもスマホはこうなる）

### 2. hub 越しにツリーまで開けるか（設定 `file_view`）
- A．`local`：ツリーはローカルのポータルだけにする。hub 越しは MCP で開いたファイルと、transcript に記録されたファイルだけ
- B．`all`：hub 越しでもツリーを開ける。スマホから統括を使うときに便利
- C．`off`：使わない
- **採用：既定を B（`all`）にし、A を選べるようにする。secure preset では C にする**（2026-11-30）

### 3. MCP から開いたことの伝え方
- A．**セッションの行に列を足す（おすすめ）**。ポータルの再起動でも消えず、TUI も同じ値を読める。チャットはもう行を読んでいる
- B．collector のメモリに置く（statusline と同じ形）。DB は変えずに済むが、再起動で消え、ルートが 1 本増える
- C．transcript のツール呼び出しだけで済ませる。サーバ側は変えずに済むが、親に出す使い方ができない

### 4. TUI
- A．段階 3 で `f` キーを足す。右ペインにプレーンテキストを出し、見出しにだけ色を付ける
- B．**やらない。ポータルだけにする（採用）**

## 段階と作業量の見込み

| 段階 | 中身 | 見込み |
|---|---|---|
| 1（最小で役に立つ） | `internal/fileview`（範囲の制限・拒否リスト・テスト）、`/hub/fs/list` と `/hub/fs/read`、allowlist、設定 `file_view`、ポータルのファイルペイン（ツリー・Markdown・テキスト・画像・自動更新）、`open_file`（self のみ、`line` / `heading`）、行の列、チャットの「開く」カード、i18n、CLAUDE.md と usage | PR 2 本（Go で約 650 行、JS で約 500 行）。hub 対応を含めて 2〜2.5 日 |
| 2 | コードの色付け（highlight.js を vendor に置く）、変更のあるファイルだけのツリーと「差分」ボタン、ファイル名での検索、目次 | PR 1〜2 本。1 日 |
| 3 | mermaid（vendor に置く） | PR 1 本。0.5 日 |

### ローカルモードと hub モードの出し方
- A．**最初から両方に対応する（おすすめ）**。API が同じ `/api/d/<device>/hub/fs/…` で、制限はファイルを持つホスト側だけで掛けるので、hub モード向けに足す作業は、allowlist の 2 行、`file_view` の `all` の判定、`no-store`、hub のテスト（`TestHubAllowed`、`peer_test`、`readtoken_test`）に収まる。段階 1 の見込みに +0.5 日。ホストをまたぐ親（`target: "parent"`）も、記録を子の行に置くので、段階 2 のまま追加の作業は要らない
- B．ローカルモードを先に出し、hub は次の PR にする。最初の PR は小さくなるが、作業の中身は A と同じで、hub の allowlist のテストを後回しにするだけになる
- C．ローカルモードだけ出し、hub は様子を見てから決める。中継の確認を先送りできるが、kameneko が hub 構成でも使えることを求めているので、外れる

## 決めたこと（2026-11-30、kameneko）

1. 右ペインの出し方：A。既存の `#side` を育て、右に出すペインは 1 枚だけにする
2. hub 越しのツリー：`file_view` の既定を `all` にする。hub 越しでもツリーを開ける。secure preset では `off` にする。ローカルモードと hub モードは最初から両方に対応する（出し方の案 A）
3. 拒否リスト：おまかせ。上の「開かないもの」のとおり（`.terraform/`、`*.tfstate*`、`*.tfvars`、`secrets.*`、`*.kdbx` を足し、`.claude/` は丸ごとは拒否しない）
4. `open_file` の出し先：`self` と `parent` の両方を段階 1 に入れる。どちらに出すかはエージェントが状況に応じて `target` で選ぶ
5. TUI：やらない

## 実装（段階 1、2026-11-30）

- `internal/fileview`：cwd 配下に限る判定（`os.Root` で開き、symlink は解決して確かめる）、拒否リスト（`Denied`）、サイズ上限、`CheckView`
- `internal/server/fileview.go`：`GET /hub/fs/list` と `GET /hub/fs/read`（トンネル経由だけ。peer は断る）、`POST /api/sessions/{id}/view`（ループバックだけ）
  - `..` を含むパスは、cwd の中に戻ってくる形でも一律に断る
- 設定 `file_view`：既定 `all`。secure preset で `off`
- MCP `open_file`（`--read-only` でも出す）。instructions は上限（3,500 文字）まで余りが 28 文字しかないので足さず、ツールの説明文で使い所を伝える
- ポータル：`openFilePane` / `filePane`（`#side`）、チャットのバーの「ファイル」、`checkViews`、`open_file` のツール呼び出しカードの「開く」
- 段階 2 以降に回したもの：コードの色付け、変更のあるファイルだけのツリーと「差分」ボタン、ファイル名での検索、目次、mermaid

