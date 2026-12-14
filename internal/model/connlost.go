package model

// ConnNudge is what ccdash types into a hosted session whose turn ended on
// "API Error: Connection lost mid-response" once the network answers again
// (internal/server/connlost.go, docs/decisions/0015-connection-lost.md). It
// only asks the session to go on; it never answers a prompt.
const ConnNudge = "通信が切れて止まっていました。つながったので、止まったところから続けてください。"

// ConnGaveUpReason is the attention reason of a hosted session ccdash
// stopped telling to go on (it lost the connection again each time, or the
// network didn't come back in time): the operator sends the next prompt.
const ConnGaveUpReason = "接続切れ: 続きを送ってください"
