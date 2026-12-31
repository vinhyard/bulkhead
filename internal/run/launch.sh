# Starts Claude Code in a guest, as the guest's user. The first two lines of the
# input are secrets: the model sign-in and the run's token. The rest is the goal,
# which Claude Code reads itself.
# Usage: launch.sh PROJECT TOOLS GATEWAY-URL MODEL SIGN-IN-VARIABLE SESSION REACH
# REACH ends a sentence about what the guest reaches.
IFS= read -r login
IFS= read -r run
cd "$1" || exit 1
export "$5=$login" BULKHEAD_RUN="$run" ANTHROPIC_CUSTOM_HEADERS="x-bulkhead-run: $run"
export PATH="$2/bin:$PATH" ANTHROPIC_BASE_URL="$3"
export CLAUDE_CODE_MAX_OUTPUT_TOKENS=32000 BASH_MAX_TIMEOUT_MS=600000
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1 GIT_TERMINAL_PROMPT=0
export GIT_AUTHOR_NAME=Bulkhead GIT_AUTHOR_EMAIL=bulkhead@localhost
export GIT_COMMITTER_NAME=Bulkhead GIT_COMMITTER_EMAIL=bulkhead@localhost
session=$6
# The guest is the wall, so Claude Code asks for no permission inside it. Two tools
# would only fail: the gateway refuses WebSearch, which runs at Anthropic, and
# WebFetch first asks Anthropic about each website, at an address no profile allows.
# For websites that a profile allows there is curl. Bulkhead's own tools answer at the
# gateway. Claude Code puts the token in itself, so no command line shows it, and must
# wait longer for an answer than Bulkhead waits for the owner.
set -- --model "$4" --dangerously-skip-permissions --disallowedTools WebSearch WebFetch \
	--mcp-config '{"mcpServers": {"bulkhead": {"type": "http", "url": "'"$3"'/bulkhead/tools", "headers": {"x-bulkhead-run": "${BULKHEAD_RUN}"}, "timeout": 90000000, "alwaysLoad": true}}}' \
	--output-format stream-json --verbose --append-system-prompt \
	"You work in a throwaway virtual machine that reaches $7 When you are done, every change to the files of this Git project is taken out as one patch for its owner to review, committed or not. There is nowhere to push. The tools of the server bulkhead reach the owner on the Mac: use request_egress if you cannot go on without one more website, ask_user if only the owner can know something, and propose_memory for what the next one here should know. If the folder .bulkhead/notes is there, read what earlier runs noted. When you are done, hand in with submit_result. If you do not have that tool, end your last message with a line that names the checks the patch still needs because you could not run them here, such as \"Proof needed: ci, app\". Write ci for the project's own hosted checks, app for a check in an app you cannot run here, mac for a build or a check on a real Mac, or none."
# A run that was stopped goes on with its conversation. One that was stopped before
# Claude Code wrote anything down starts with its goal, and the ID must be free then.
if grep -qs '"type":"user"' "$HOME"/.claude/projects/*/"$session.jsonl"; then
	exec claude -p "$@" --resume "$session" <<-'END'
		You were stopped before you were done, and may go on now. The files are as you left them, but whatever was still running has ended. Go on from where you were until the goal is reached.
	END
fi
rm -f "$HOME"/.claude/projects/*/"$session.jsonl"
exec claude -p "$@" --session-id "$session"
