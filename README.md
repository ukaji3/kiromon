# きろもん kiromon 

CLIツール（kiro-cliなど）の状態を監視し、入力待ち/実行中を検出して通知するユーティリティ。

Kiro にタスクを依頼して完了した際に、読み上げソフトなどでユーザーにお知らせするような用途を想定。

実装は、ユーザーのプロンプト入力待ちになったら、定義した子プロセスに引数を与え起動する。


## サポートOS

| OS | サポート | 備考 |
|----|---------|------|
| Linux | ✅ | `$XDG_RUNTIME_DIR` を使用 |
| macOS | ✅ | `$TMPDIR` を使用 |
| Windows | ❌ | PTY非対応 |

## インストール

```bash
go install github.com/ukaji3/kiromon/cmd/kiromon@latest
```

または、ソースからビルド:

```bash
git clone https://github.com/ukaji3/kiromon.git
cd kiromon
make build
```

`./kiromon` ができます。make がない環境では、同じ処理の `go build -o kiromon ./cmd/kiromon` を実行してください。

## 使い方

### 基本（スタンドアロンモード）

コマンドの実行と監視を1プロセスで行います。状態変化時に通知コマンドを実行できます。

```bash
# notify-sendで通知（終了時のみ）
kiromon -c notify-send -me "タスク完了" kiro-cli chat

# 読み上げソフトと連動（開始・終了両方）
kiromon -c voicevox-speak-standalone -ms "{time}、タスクを開始したのだ" -me "{time}、タスクを終了したのだ。処理時間は、{duration}だったのだ。" kiro-cli chat -a -r

# macOSのsayコマンドで読み上げ（開始・終了両方）
kiromon -c say -ms "{time}、タスクを開始したのだ" -me "{time}、タスクを終了したのだ。処理時間は、{duration}だったのだ。" kiro-cli chat -a -r
```

#### オプション

| オプション | 説明 |
|-----------|------|
| `-c <cmd>` | 状態変化時に実行するコマンド（必須） |
| `-ms <msg>` | 開始時（running状態）のメッセージ。省略時は開始時の通知なし |
| `-me <msg>` | 終了時（waiting状態）のメッセージ。省略時は終了時の通知なし |
| `-log <path>` | ログファイルパス。省略時はファイルに出力せず、syslog にだけ記録する（設定ファイルの `log_path` でも指定できる） |
| `-min-duration <dur>` | これより短いタスクでは終了を通知しない（開始の通知は出る）。`5s`、`1m30s` のように指定する |
| `--` | これ以降を監視対象コマンドとして扱う（オプションの区切り） |

#### プレースホルダ

メッセージ内で以下のプレースホルダが使用できます：

| プレースホルダ | 説明 |
|---------------|------|
| `{time}` | 現在時刻（xx時xx分xx秒形式、0の部分は省略） |
| `{duration}` | タスク処理時間（xx時間xx分xx秒形式、0の部分は省略） |

```bash
# 処理時間を通知
kiromon -c notify-send -me "タスク完了 処理時間: {duration}" kiro-cli chat

# 時刻と処理時間を両方表示
kiromon -c say -me "{time} タスク完了。{duration}かかりました" kiro-cli chat
```

監視対象コマンドが `-` で始まるオプションを持つ場合は `--` で区切ります：

```bash
kiromon -c notify-send -ms "開始" -me "完了" -- some-cmd --verbose --debug
```

#### 動作

- 監視ログは syslog に出力（`journalctl -t kiromon` で確認できる）。`-log` か設定ファイルの `log_path` を指定すると、そのファイルにも出力
- 通知コマンドの出力も同じ出力先に記録
- ターミナルにはコマンドの出力のみ表示
- 状態変化後1秒間安定してから通知（デバウンス処理）
- 起動してから最初に Enter キーが押されるまでは、画面出力から推定した状態変化を通知しない。起動直後の入力待ちを「タスクの終了」と通知しないため。端末が標準入力に送る応答（カーソル位置、背景色、フォーカスの通知など）は Enter とみなさない。フック連携による状態変化は、この対象にならない

### 通知なしで実行

単純にコマンドを監視付きで実行（ステータスファイルのみ出力）:

```bash
kiromon kiro-cli chat
```

### kiro-cli のフック連携（推奨）

kiro-cli（CLI V3）のフック機能を使うと、kiro-cli 自身がプロンプトの送信とターンの終了を kiromon に知らせます。
kiro-cli の TUI は変化した行だけを書き換えるため、画面出力からの推定ではターンの完了（入力待ち）を検出できないことがあります。フック連携ではこの推定を使わずに、開始・終了を検出します。

#### 設定

```bash
kiromon -init-hooks
```

`~/.kiro/hooks/kiromon.json` を作成します（すでにある場合は上書きしません）。
SessionStart / UserPromptSubmit / Stop / SessionEnd の4つのフックが登録され、どれも `kiromon -hook` を実行します。
コマンドには実行した kiromon の絶対パスが書き込まれるので、kiromon を別の場所に移した場合はファイルを削除して作り直してください。

設定後は、これまでどおり kiromon 経由で kiro-cli を起動します。

```bash
kiromon -c say -ms "開始" -me "終了。{duration}かかりました" kiro-cli chat
```

#### 動作

| kiro-cli のイベント | kiromon の状態 |
|-------------------|---------------|
| UserPromptSubmit（プロンプトの送信） | running（開始を通知） |
| Stop（ターンの終了） | waiting（終了を通知） |
| SessionStart | セッションを記録（kiro-cli 3.10.2 と 3.11.1 では最初のプロンプトと同時に実行される） |
| SessionEnd | そのセッションの記録を削除 |
| （Stop のないターン終了） | waiting（終了を通知）。下の「中断したターン」を参照 |

- 最初のフックイベントを受け取った時点で、その kiromon は画面出力からの推定をやめ、フックで受け取った状態を使います（例外は下の「中断したターン」だけです）。ステータスJSONの `detection` が `hook` になります。
- 最初のフックイベントは最初のプロンプトの送信時に届きます。それまでは画面出力からの推定で動きますが、最初の Enter までは通知しません（上の「動作」を参照）。
- フックの状態は正確なので、デバウンス（1秒待ち）は行いません。
- サブエージェントなどの子セッションのイベントは無視します（`session_id` が `KIRO_SESSION_ID` と一致するイベントだけを使います）。
- kiromon を経由せずに起動した kiro-cli のセッションでは、`kiromon -hook` は何もせずに終了します。
- `kiromon -hook` は常に終了コード 0 で終わり、標準出力にも標準エラーにも何も書きません。kiro-cli はフックの終了コードと出力を見て、エージェントに作業を続けさせたりプロンプトを止めたりするためです。エラーは syslog（`journalctl -t kiromon`）に出ます。

#### 中断したターン

Ctrl+C でターンを中断すると、kiro-cli は Stop フックを実行しません（kiro-cli 3.10.2 と 3.11.1 で確認。Esc での中断は未確認）。
このため kiromon は、フックの状態が running のあいだ画面出力も見て、次の3つがそろったらターンが終わったとみなし、終了を通知します。

1. プロンプトの送信より後に、入力欄に待機中の表示（`ask a question or describe a task`）が描かれた
2. そのあと、作業中の表示（`Kiro is working`）が描かれていない
3. 出力が3秒以上止まっている

kiro-cli 3.11.1 での実測では、中断から終了の通知まで約7秒かかりました（ストリーミング中・思考中の中断とも6.6秒）。中断の直後と約3秒後に描画があり、そこからさらに3秒待つためです。
次のプロンプトを送信すると running に戻り、開始が通知されます。中断後に入力欄へ文字を打つだけでは running に戻りません。

#### 制限

- kiro-cli は信頼済み（trusted）のワークスペースでだけフックを実行します（kiro-cli 3.10.2 の実装による）。信頼していないワークスペースでは、画面出力からの推定で検出します。
- 「中断したターン」の推定は画面の表示に頼るため、kiro-cli の TUI の表示が変わると働かなくなることがあります。そのときは中断後も running のままになり、次のターンの Stop で終了が通知されます。
- kiromon 経由で起動した kiro-cli の中のシェルから別の kiro-cli を起動すると、その kiro-cli のイベントも外側の kiromon に届きます。
- フック連携をやめるには `~/.kiro/hooks/kiromon.json` を削除します。

---

## 外部監視（副機能）

別プロセスから状態を監視する機能です。複数インスタンスの一括監視などに使用します。

### 状態を確認

```bash
# 全インスタンスを表示
kiromon -s kiro-cli

# 特定PIDのみ表示
kiromon -s kiro-cli -p 12345
```

### デーモンモードで監視

状態変化時に外部コマンドを実行:

```bash
# notify-sendで通知
kiromon -s kiro-cli -d -c notify-send

# 特定PIDのみ監視
kiromon -s kiro-cli -d -p 12345 -c notify-send

# カスタムメッセージ
kiromon -s kiro-cli -d -c notify-send -ms "タスク開始" -me "タスク完了"

# 終了時のみ通知
kiromon -s kiro-cli -d -c notify-send -me "タスク完了"

# ポーリング間隔を変更（デフォルト: 2秒）
kiromon -s kiro-cli -d -i 5

# カスタムプロンプトパターン
kiromon -s kiro-cli -d -r '> ?$' -me "完了" -c notify-send
```

### 監視中プロセス一覧

```bash
kiromon -l
```

出力例:
```
Monitored processes:
----------------------------------------------------------------------
⏳ vim                  PID:12345    idle: 2.3s
📦 kiro-cli (3 instances)
   🔄 PID:23456    idle: 1.2s
   ⏳ PID:34567    idle: 5.0s
   🔄 PID:45678    idle: 0.5s
```

**注意**: デーモンモードは、ステータスファイルの状態が変わると通知します。スタンドアロンモードと違い、起動直後に入力待ちになったときも終了として通知します。

**注意**: スタンドアロンモード使用時は、同じコマンドに対してデーモンモード（`-s -d`）を同時に実行しないでください。両方から通知が発火し、コマンドが2回呼ばれます。

---

## 状態

| 状態 | 説明 |
|------|------|
| 🔄 running | コマンド実行中 |
| ⏳ waiting | 入力待ち（プロンプト検出） |
| ⏹ stopped | 終了 |

## プロセス間通信

kiromonはファイルベースのIPCを使用して、ラッパープロセスとモニタープロセス間で状態を共有します。

### アーキテクチャ

```
┌─────────────────┐         ┌──────────────────┐
│  kiromon        │         │  kiromon -s -d   │
│  (wrapper)      │         │  (monitor)       │
│                 │         │                  │
│  ┌───────────┐  │  JSON   │  ┌────────────┐  │
│  │ PTY       │──┼────────►│  │ File Watch │  │
│  │ Capture   │  │  file   │  │ + Polling  │  │
│  └───────────┘  │         │  └────────────┘  │
│        │        │         │        │         │
│        ▼        │         │        ▼         │
│  ┌───────────┐  │         │  ┌────────────┐  │
│  │ State     │  │         │  │ Callback   │  │
│  │ Detection │  │         │  │ Command    │  │
│  └───────────┘  │         │  └────────────┘  │
└─────────────────┘         └──────────────────┘
```

### ステータスファイル

状態は以下の場所にJSONで保存されます:

- Linux: `$XDG_RUNTIME_DIR/kiromon/<name>-<pid>.json`
- macOS/その他: `$TMPDIR/kiromon-<uid>/<name>-<pid>.json`

同じコマンドを複数起動した場合、PID付きのファイル名で区別されます。

### ファイルロック

- 書き込み: アトミック書き込み（一時ファイル→リネーム）で競合を防止
- 読み取り: `flock(LOCK_SH)` で共有ロックを取得

### ステータスJSON形式

```json
{
  "state": "waiting",
  "command": "kiro-cli chat",
  "pid": 12345,
  "start_time": "2024-01-01T12:00:00Z",
  "updated_at": "2024-01-01T12:01:00Z",
  "last_lines": ["output line 1", "output line 2"],
  "last_line": "> ",
  "idle_detected": true,
  "idle_seconds": 5.2,
  "detection": "pty"
}
```

| フィールド | 説明 |
|-----------|------|
| `state` | `running`, `waiting`, `stopped` |
| `command` | 実行中のコマンド |
| `pid` | プロセスID |
| `last_lines` | 直近20行の出力 |
| `last_line` | 現在の行（プロンプト検出用） |
| `idle_detected` | 画面出力からの推定で入力待ちと判定したか（フックで検出しているあいだも参考値として記録） |
| `idle_seconds` | 最後のI/Oからの経過秒数 |
| `detection` | 状態の検出方法。`hook`（kiro-cli のフック）または `pty`（画面出力からの推定） |

### 外部連携

ステータスファイルを読み取ることで、他のツールからも状態を取得できます:

```bash
# シェルスクリプトから状態を取得（PID付きファイル名）
cat $XDG_RUNTIME_DIR/kiromon/kiro-cli-12345.json | jq .state

# 全kiro-cliインスタンスの状態を取得
for f in $XDG_RUNTIME_DIR/kiromon/kiro-cli-*.json; do
  echo "$(basename $f): $(jq -r .state $f)"
done

# 入力待ちになったら通知
while true; do
  state=$(cat $XDG_RUNTIME_DIR/kiromon/kiro-cli-*.json 2>/dev/null | jq -r .state | head -1)
  if [ "$state" = "waiting" ]; then
    notify-send "kiro-cli is waiting"
    break
  fi
  sleep 1
done
```

### クリーンアップ

- プロセス終了時にステータスファイルは自動削除
- 24時間以上古いファイルは起動時に自動クリーンアップ
- 死んだプロセスのファイルも起動時に削除

## 設定ファイル

`~/.config/kiromon/config.yaml` でデフォルト設定を管理できます（オプション）。環境変数 `XDG_CONFIG_HOME` が設定されているときは `$XDG_CONFIG_HOME/kiromon/config.yaml` を使います。

`kiromon -init` で設定ファイルのテンプレートを作成できます。

サンプル設定ファイル: [docs/config.example.yaml](docs/config.example.yaml)

```yaml
# デフォルトの通知コマンド
default_command: notify-send

# ログファイルパス
log_path: ~/kiromon.log

# コマンドごとのプリセット
presets:
  kiro-cli:
    command: voicevox-speak-standalone
    start_msg: "{time}、タスクを開始したのだ"
    end_msg: "{time}、タスクを終了したのだ。処理時間は、{duration}だったのだ。"
```

`log_path` の先頭の `~/` は、ホームディレクトリに展開されます。

設定ファイルが存在しない場合は、組み込みのデフォルト値が使用されます。
コマンドラインオプションは設定ファイルより優先されます。

## ライセンス

MIT License
