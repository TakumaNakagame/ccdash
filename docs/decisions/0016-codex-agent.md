# 0016 — Codex のセッションも動かす（agent の層）

- Date: 2026-12-19
- Status: Accepted（2026-12-19、kameneko。実装は下の「進め方」の順）

## 背景

- Claude のセッションから OpenAI の Codex CLI に仕事を渡し、返事を読みたい。人も、ポータル・Android・TUI で同じように見て操作したい
- ccdash は Claude Code を前提に作ってある。会話の記録・起動の引数・hook・画面の読み取り・MCP の呼び出し元の見分け方が、どれも Claude Code の形に依存する

## 調べたこと（Codex CLI 0.171.0）

「実測」は、使い捨ての `CODEX_HOME` と手元の偽 API で確かめたもの。OpenAI の API は呼んでいない。

| 項目 | Codex | 出どころ |
|---|---|---|
| 会話の記録 | `~/.codex/sessions/YYYY/MM/DD/rollout-<時刻>-<id>.jsonl`。形式は Claude と別で、公式も安定した形式ではないと書いている | 実測・公式 |
| hook | SessionStart / UserPromptSubmit / PreToolUse / PostToolUse / PermissionRequest / Stop / SessionEnd など。stdin の主な項目名は Claude とほぼ同じ。handler は command と mcp_tool で、http の記載は無い | 実測・公式 |
| hook の信頼 | 新しい hook・変わった hook は、人が確認するまで動かない。管理者の `requirements.toml` に書いた hook は、方針として信頼される | 実測（前半）・公式 |
| 承認の返事 | PermissionRequest の hook が `decision.behavior` を返すと効く（deny で確認）。`updatedPermissions` は使えない。MCP の道具の呼び出しも、この hook を通る | 実測・公式 |
| 再開 | `codex resume <id> "<依頼>"`。id も記録のファイルも変わらない | 実測 |
| 貼り付け | 複数行の bracketed paste と Enter が、1 つの依頼になる | 実測 |
| MCP | stdio の MCP を使える。instructions はモデルに届く。環境変数は `env_vars` に書いたものを渡せる | 実測 |
| 共有デーモン | 既定で、複数の TUI が 1 つの app-server を共有する。**hook と MCP には、最初に起動した TUI の環境変数が渡る** | 実測 |

最後の行が効く。ccdash は環境変数の目印（`CCDASH_WRAPPER_PID`）で PTY とセッションを結ぶので、デーモンを使うと B の会話が A のものになる。`--no-daemon` を付けると正しく分かれた。

## 決めたいこと

### 1. PTY で動かす。app-server は使わない

Codex も Claude と同じく ccdash の PTY で対話画面を動かす（`codex --no-daemon`）。端末の表示・入力・再開・伝言の仕組みをそのまま使える。
app-server（JSON-RPC）は状態と承認をきれいに取れるが、experimental で、端末の表示とは別の操作画面を作ることになる。`codex exec` は途中で承認や追加の依頼を受けられない。

### 2. agent の層（`internal/agent`）

`sessions.agent`（"" = claude、"codex"）を足し、`model.Session.Agent` でクライアントに渡す。再開のときは行の値に従う。違いは次の口にまとめる。

| 口 | claude | codex |
|---|---|---|
| 起動・再開の引数 | 今のまま | `--no-daemon`、`-m`、`-c model_reasoning_effort=…`、`resume <id>` |
| フォルダの信頼 | `~/.claude.json` | `config.toml` の `projects` |
| セッションの発見 | `~/.claude/projects` | `~/.codex/sessions` |
| 動いているか | `~/.claude/sessions/<pid>.json` | PTY が生きているか＋ hook |
| 会話の読み取り | そのまま | Claude の形の JSONL に変換 |
| 画面の判定 | 今の `screenprompt` | Codex 用の判定 |
| hook の設置 | `settings.json` | Codex の hook の設定 |
| できること（capabilities） | 全部 | 下の「最初はやらないこと」を除く |

### 3. 会話は collector で Claude の形に変える

サーバーは今、会話の記録を生の JSONL で配り、Web・Android・Go の 3 つの読み取りがそれぞれ解釈している。collector が Codex の記録を Claude の形にして配れば、3 つとも直さずに済み、`get_session`・`my_sessions`・handoff-mcp からも Codex の返事が読める。
Codex の記録の形式は変わりうるので、読むのは collector の 1 か所だけにし、知らない種類の行は捨てて数を記録する。Codex の版を固定し、版ごとの記録の見本でテストする。

### 4. セッション間の会話

- **Claude → Codex**: `start_session` に `agent: "codex"` を足す。追加の依頼は `tell_session`。Claude Code の SendMessage は Codex に届かないので、`reach` は `tell_session` になる
- **Codex → Claude**: Codex には `ccdash mcp --agent codex` をつなぐ。出す道具は `set_status` と、親あての `tell_session` だけ。ほかのセッションの会話を読む道具は出さない（Claude の会話の中身が OpenAI に渡るため）
- **呼び出し元の見分け方**: プロセスの親をたどる今の方法は使わない。PTY の目印を collector に聞いて決める。分からなければ失敗にする（Claude のシェルから起動した Codex を、その Claude と取り違えないため）
- `set_status` を呼ばずに終わったターンは、Claude と同じく Stop で done にし、返事を `my_sessions` の「報告あり」に出す

### 5. 伝言は承認にならない

- 伝言の見出し（`[ccdash 伝言]`）は collector が付けるので、Codex にも同じものが届く。決まりの文は MCP の instructions に入れる
- **打つ条件を Claude より厳しくする**: 今の `typeBlocked` は「知っているダイアログが無ければ打つ」。Codex のダイアログを見落とすと、伝言の Enter が承認の答えになる。Codex では「入力待ちの画面だと確かめられたときだけ打つ」にし、分からない画面では queued のままにする。`inputBlocked`（外部の送り手）と予約の再起動も同じ判定を使う
- 承認は人が ccdash の承認カードか端末で答える。「今後も許可」は Codex の hook では返せないので、カードには出さない
- Codex が自分で持つ道具（`codex_tui` の `send_message_to_thread`・`create_thread` など）は、ccdash を通らずにほかの会話へ書ける。ccdash が起動するときに止める。止め方は実装の最初に確かめ、止められなければここに戻って決め直す

### 6. 権限

`--dangerously-bypass-…` は使わない。既定は `on-request` と作業フォルダだけ書けるサンドボックス。`start_session` から権限を広げる引数は受けない。
`set_status` と親あての `tell_session` だけは、毎回の確認なしで通す。

### 7. 最初はやらないこと

Codex のセッションでは、統括の役割・ログインし直し・接続切れの続行・サブエージェントの表示・スキルの補完・ステータス行・費用の見積もりを出さない。クライアントは capabilities を見て隠す。

## 進め方

1. `agent` の列と層を入れる。Claude の動きは変えない（今のテストがそのまま通ること）
2. Codex の発見・会話の変換・起動・再開。人がポータルから起動して読めるところまで。Web と Android の両方に agent の印と、起動のときの選択を入れる
3. hook・状態・承認・画面の判定
4. `start_session` の `agent`、`ccdash mcp --agent codex`、`tell_session`。**3 が済むまで、Codex への伝言は断る**
5. `fakecodex` の e2e（起動 → 承認 → 返事 → 伝言 → 再開、承認が出ている間の伝言が打たれないこと）

## 実装して分かったこと（2026-12-19、Codex 0.179.0）

- hook・承認（allow / deny）・再開・目印の分かれ方は 0.171.0 と同じだった。本物の Codex と collector で、起動 → 承認カードで許可 → 返事の表示 → 再開まで通した（API は手元の偽物）
- hook の確認画面では、数字キーが選択を動かすだけで、Enter で決まる。知らない画面に Enter を打たない決まり（5）は外せない
- git リポジトリでは、フォルダを信頼するか聞かれる。`trusted_dirs` の中なら、起動の引数（`-c projects=…`）で信頼を渡す
- サンドボックスと承認の方針は、起動の引数では渡さない。渡すと、その機械の Codex の設定（読ませない場所など）を上書きしてしまう
- hook は `~/.codex/hooks.json` に入れる（`ccdash install-hooks --codex`）。信頼するのは人
- `ccdash mcp --agent codex` は、ccdash が起動するセッションにだけ起動の引数で渡す。Codex の設定ファイルは書き換えない。どのセッションかは PTY の目印で決め、分からなければ失敗にする
- 入力欄の上下は、ふつうの端末では罫線、ccdash の端末では空行になる。判定は、入力欄の文・その上下・キーの案内の 3 つがそろったときだけ「空の入力欄」とする
- モデルの API の形の記録（`response_item`）ではなく、表示用の記録（`item_completed`）だけを読む。差し込まれた指示が混ざらず、コマンドも実際に動いた形で出る

- e2e は `fakecodex`（C1〜C3）。C2 は、空の入力欄の判定を外すと落ちることも確かめた
- Claude Code に一度もログインしたことが無く、Codex の設定がある機械では、「ログインが切れている」と出さない

## Claude と同じ操作に近づける（2026-12-19、kameneko「Claudeに近い形で使いたい」）

| 操作 | Codex での実現 |
|---|---|
| モデルの切り替え | チャットのモデル名から開くメニュー。`/model <id> --reasoning=<段階>` を打つ（そのセッションだけが変わることを実物で確かめた）。作業中は打たない |
| モデルの一覧 | Codex 自身の一覧（`models_cache.json`）を `GET /api/start-info` の `codex_models` で配る。effort の段階はモデルごと |
| 既定のモデル | 設定 `default_codex_model` / `default_codex_effort`（新しいセッションだけ） |
| ステータス行 | 記録の `token_count`・`turn_context` から、Claude Code の statusLine と同じ形の JSON を作る。費用は出さない（ChatGPT のプランにはセッションごとの費用が無い） |
| 質問・確認の画面 | `codexPrompt` が画面から読み、カードにする。答えは矢印と Enter（数字キーは画面によって決定にならない） |
| `/` の一覧 | `CODEX_SLASH`。会話を消す・ログアウトするものは載せない |

- effort の `persistent` は選ばせない。何時間も続けて動き、見ていない間に利用枠を使うため
- `codex_tui` の、ほかの会話へ書き込む道具（`send_message_to_thread`・`create_thread`・`fork_thread`）は、`hook.sh` が PreToolUse で拒否する。`hooks.json` の中身は変わらないので、信頼のやり直しは要らない
- Codex しか無い機械でも、ccdash を更新すると次の起動で `hook.sh` が新しくなる（`hookcfg.CodexStale`）

## Enter で送られないことがある（2026-12-28、kameneko の報告）

ポータルから送った 1 行が Codex の入力欄に残り、Enter が改行になっていた。Codex は、素早く続けて届いた文字とその直後の Enter を貼り付けとみなし、その Enter を改行にする。ccdash は 1 行の文を生のまま書き、120 ms 待って Enter を送っていたので、この判定に当たった。本物の Codex 0.179.0 と手元の偽 API で、それぞれ 3 回ずつ確かめた。

| 送り方 | Enter までの間 | 結果 |
|---|---|---|
| 生の文字（短い文・日本語・長い英文・`/model …`） | 0 ms・120 ms | 0/3 送られた |
| 生の文字 | 300 ms 以上 | 3/3 送られた |
| bracketed paste | 0〜1000 ms のどれでも | 3/3 送られた（`/model` も効く） |

直し方（`typeInto`、`internal/server/codexsend.go`）:

- Codex には、文をいつも bracketed paste で送る。Web・Android・TUI・伝言・外部の送り手は、どれも `POST /pty/{key}/input` か `typeInto` を通るので、直すのは collector だけで済む
- Enter の 0.7 秒後に画面を読み、入力欄にまだ文が残っていて（`codex.ComposerHolds`）確認の画面が出ていなければ、Enter をもう一度送る
- その 1.5 秒後もまだ残っていれば、セッションを要対応（`未送信: <文の頭>`）にする。次の依頼で消える
- `fakecodex` も同じ癖（打った文字から 200 ms 以内の Enter は改行）を持つので、e2e の C4 が元の不具合を再現する

## まだ確かめていないこと

- 本物のモデルが `set_status` の決まりを守るか
- `apply_patch` の承認、複数の質問（`request_user_input`）の画面
- `requirements.toml` での hook の配布（公式の記載だけ）
