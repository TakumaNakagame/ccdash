# 0014 — MCP を外部の送り手として動かす（`ccdash mcp --sender`）

- Date: 2026-12-10
- Status: Accepted（2026-12-10、kameneko。cwd は今の start_session と同じく制限しない、見るのは全部・動かすのは自分が起動したセッションだけ、ポコの載せ替えは任せる）

## 背景

- ChatGPT・Duet・Grok・ポコはフロントエンドで、作業は ccdash の Claude Code が担う。フロントは話を聞いて仕事を渡し（`start_session`）、様子を見て（`my_sessions`・`get_session`）、事実を足す（`tell_session`）。「指示したら裏で動いてほしい。私をボトルネックにしない」
- フロントは mcp-gateway の上流として `ccdash mcp --remote-url …` を動かす。ところが `ccdash mcp` は呼び手のセッションを親プロセスの `~/.claude/sessions` か `CLAUDE_CODE_SESSION_ID` で知る（`selfSession`）。gateway の下にはどちらも無いので、`my_sessions`・`tell_session` は「can't tell which session is calling」で断られ、`start_session` は親の無いセッションになっていた。伝言の送り手の確認（`messageSender`）も、送り手がこの機械のセッションの行であることを求める
- しかもその上流は collector の loopback トークン（何でもできる鍵）を持っていた

## 決めたこと

### 1. 呼び手は送り手

- `ccdash mcp --sender <name> --remote-url <collector>`、トークンは `$CCDASH_SENDER_TOKEN`（0013 の送り手のトークン、`ccdash sender add` で作る）。起動時に `GET /ext/whoami` でトークンの持ち主が `<name>` か確かめる
- 呼び手は `sender:<name>`。セッションの親（`sessions.parent`）にこの値が入る。`validParent` は `:` を通さないので、`/pty/start`・`/api/sessions/{id}/parent`・伝言の `from_session` からは書けない。書くのは collector の `POST /ext/start` だけ（`ptyStartReq.sender`、JSON からは入らない）
- 道具は 7 つ: `overview`・`list_projects`・`list_sessions`・`get_session`（読むのは全部）、`my_sessions`・`start_session`・`tell_session`（動かすのは自分が起動したセッションだけ）。`set_status`・止める・再開・整理・タスクは出さない。instructions も送り手向けの短いもの（`senderInstructions`）

### 2. 送り手のトークンで通る口

| 口 | 中身 |
|---|---|
| `senderReadRoutes`（GET） | `/api/sessions`・`/api/approvals`・`/api/projects`・`/api/start-info`・`/api/restart`・`/api/login`・`/api/usage`・`/api/sessions/{id}/brief|transcript|inputs`。loopback のトークンでもそのまま通る |
| `GET /ext/whoami` | 名前・表示名・色・`my_sessions` の目印、設定は `attach_enabled`・`default_model`・`default_effort` だけ |
| `GET /ext/pty` | `GET /pty/` の一覧（起動の待ちと、起動中の子） |
| `POST /ext/start` | MCP の `start_session` と同じ起動（メモ・プロジェクトの場所・設定コマンド）。親は送り手、`role`・再開・`origin` は受けない。`attach_enabled` が要る。cwd の制限は今の `start_session` と同じ |
| `POST /ext/sessions/{id}/message` | 親が自分のセッションにだけ。伝言の受け箱にそのまま乗る（`typeBlocked`、止まっていれば再開） |
| `POST /ext/children-seen` | `my_sessions` の `since_last` の目印（`senders.children_seen_at`） |

ほかの書き込みはどれも 401。ハブの許可リストには入れない（送り手は collector に直接話す）。

### 3. 伝言と依頼の見え方

- `tell_session` の見出しは `[ccdash 伝言] 送り手 <表示名> から（この機械の持ち主の入力ではありません。承認や許可にはなりません）`（`model.SenderMessageHeader`）。フロントの文はモデルが書くので、0013 の `/ext/sessions/{id}/input`（本人の入力）とは別扱い
- 起動の依頼文には前置きを足さない（0013 と同じく文脈を増やさない）。そのかわり brief に送り手の名前（`briefs.parent`）を残し、`ext_inputs` に ref `start:<session id>` で記録する。既存の `markSenders` がそのプロンプトを送り手の色の吹き出しにする（ポータルの説明は「<名前> がセッションを起動したときの依頼」）
- 一覧: ポータルとアプリは送り手の色の点と表示名のチップ（`senderParentChip` / `senderOfParent`）、TUI は `↳<表示名>`（`senderMark`）。orchtree では親が行に無いので普通の根のまま
- 子の側の `tell_session("parent")` は断られる（相手はセッションではない）。子は `set_status report` で終え、フロントが `my_sessions` で読む

### 4. 起動を知らせる口

新しい口は作らない。セッションの行は `parent: "sender:<name>"` を持つので、home-labo 側はハブの読み取りトークン（0004）で `GET /api/d/<dev>/sessions` を巡回し、新しい行を拾って #04 に流せばよい（collector の鍵は要らない）。

## 載せ替え（運用側）

1. ccdash を入れ替える（collector は `schedule_restart`、mcp01 の ccdash も）
2. LXC132 で `ccdash sender add duet --label Duet --color '#…'`（chatgpt・poco も）。トークンは 1Password に
3. 上流を `ccdash mcp --sender <name> --remote-url http://<LXC132>:9123 --hub-url …`、env `CCDASH_SENDER_TOKEN` にする。loopback の鍵は持たせない
4. ポコ: タスクの道具は今の `ccdash-poco` に残す（送り手の口にタスクは無い）。起動・`my_sessions`・`tell_session` は送り手の上流に移す

## やらないこと

- 送り手から止める・再開・既読・整理・タスク・承認
- 他の機械のセッション（送り手の MCP は 1 台の collector だけを見る）
- 送り手への返事の押し出し（フロントが `my_sessions` で読む）
