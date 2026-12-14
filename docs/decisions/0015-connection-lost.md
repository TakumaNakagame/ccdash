# 0015 — 接続切れで止まったセッションを、つながったら続けさせる

- Date: 2026-12-14
- Status: Accepted（2026-12-14、kameneko。0010 のログイン切れの nudge を広げる案）

## 背景

- ドックの付け替え、Wi-Fi と有線の切り替え、スリープからの復帰、VPN のつなぎ直しで、走っていたターンが「API Error: Connection lost mid-response. The response above may be incomplete.」で止まる
- Claude Code は自分では再開しない。ccdash の見た目は普通の終了（done）と同じで、何日も止まったまま気づかれない
  - 手元の 30 日で 13 回。次に人が入力するまで数分〜7 日かかっていた
- 0010 で、ログイン切れには「ログインし直したら続けてください」を打つ仕組みがある。同じ形で足せる

## 調べたこと（Claude Code 2.1.346）

- hook: StopFailure が `error: "server_error"` で発火する。これだけでは接続切れと、ほかのサーバーエラーを区別できない
- transcript: 最後のエントリが次の assistant になる
  - `"error":"server_error"`・`"isApiErrorMessage":true`・`"apiError":"connection_failed"`・model `<synthetic>`
  - 本文は「API Error: Connection lost mid-response. …」
- バックグラウンドのタスクの完了通知（`<task-notification>`）で、勝手に続きが始まることもある。transcript の末尾がまだエラーかを見れば区別できる

## 決めたこと

1. **検知**: `discovery.ConnLostLine` / `ConnLostAt`。transcript の最新のメッセージが `"isApiErrorMessage":true` かつ `"apiError":"connection_failed"` のとき、その時刻を返す
2. **続けさせる**（`internal/server/connlost.go`、`connLoop` が 15 秒ごと）
   - 対象は ccdash が動かしているセッションだけ（`ptyMap`、`pid-` の鍵は除く）。動かしていないものには打てないので触らない
   - 打つ文は `model.ConnNudge`（「通信が切れて止まっていました。つながったので、止まったところから続けてください。」）。0010 と同じく伝言の見出しは付けない。続きを頼むだけで、何かへの答えにはならない
   - 打つ条件（`connDecide` と `typeBlocked`）
     - エラーから 20 秒たっている（`connQuiet`）
     - そのエラーにはまだ打っていない（エラーのエントリの時刻を覚える。1 エラー 1 回）
     - エラーが 6 時間より古くない（`connWindow`。古いものは状況が変わっているかもしれないので、人に任せる）
     - 2 分以内に人がそのセッションへ打っていない（`connHandsOff`。raw の接続か `POST /pty/{id}/input` の入力を `ptyEntry.typedAt` に記録する。ccdash 自身の入力は数えない）
     - そのセッションへの nudge が 1 時間に 3 回未満で、前回から 2 分あいている（`connMaxPerHour`・`connGap`）
     - ネットワークが戻っている（下の 3）
     - 伝言と同じ `typeBlocked` を通る。許可待ち・画面のダイアログ・質問・needs_you・ターン中・起動直後・直前の伝言のどれでもない
   - 1 時間に 3 回打っても、また接続切れで止まったら、attention を needs_you（`model.ConnGaveUpReason`「接続切れ: 続きを送ってください」）にして人に任せる
   - 打ったら events に `notification`（`ccdash: 接続切れから再開を送信`）を残し、collector のログにも書く
3. **ネットワークが戻ったか**（`connNetOK`）
   - 設定 `connection_check_command` があれば、それをログインシェル（`$SHELL -i -c`、`SafeEnv`、10 秒）で動かし、終了コード 0 なら戻ったとみなす。VPN の確認など、マシンの事情はここに書く
   - 無ければ、Claude Code の API のホストに HTTPS の HEAD を送り、何か応答（4xx・5xx を含む）が返れば戻ったとみなす（5 秒）
     - ホストは `ANTHROPIC_BASE_URL`（環境変数、なければ `~/.claude/settings.json` の `env`）、なければ api.anthropic.com
   - 打つ候補があるパスでだけ確かめる（1 パス 1 回）
4. **止め方**
   - 設定 `auto_continue`（既定 ON）。OFF なら何もしない。TUI の設定画面、または `ccdash` の settings の書き込みで切り替える
   - `connection_check_command` はコマンドを動かすので、`session_setup_command` と同じく LocalOnly（remote mode・hub からは変えられない）

## 採らなかったもの

- 外から `POST /pty/{id}/input` で打つスクリプト（launchd）: 画面のダイアログ判定（`screenReason`）を外から真似できず、許可のプロンプトに Enter が入るおそれがある。伝言の送り先を親子に限っている決まりを、別の口から回り込むことにもなる
- `tell_session` / 伝言（`/api/sessions/{id}/message`）: 送り先が親子に限られる。それに、伝言の見出し（「承認や許可にはなりません」）は人の指示を運ぶためのもので、ccdash 自身の合図には合わない
- 止まったプロセス（claude が終わったもの）を `claude --resume` で起こす: 何日も前の作業を勝手に再開するのは危ない。対象外にする

## 限界

- 人が入力欄に打ちかけて送っていない文字は見えない。2 分以内に打ったものは避けるが、それより前に打ちかけたまま離れた文は、nudge の文と一緒に送られる
- `server_error` のうち `connection_failed` 以外（overloaded など）は対象にしない
- ccdash の外（素の端末）で動くセッションは対象外
