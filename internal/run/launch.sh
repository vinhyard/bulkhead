# Starts Claude Code in a guest, as the guest's user. The first two lines of the
# input are secrets: the model sign-in and the run's token. The rest is the goal,
# which Claude Code reads itself.
# Usage: launch.sh PROJECT TOOLS GATEWAY-URL MODEL SIGN-IN-VARIABLE
IFS= read -r login
IFS= read -r run
cd "$1" || exit 1
export "$5=$login" ANTHROPIC_CUSTOM_HEADERS="x-bulkhead-run: $run"
export PATH="$2/bin:$PATH" ANTHROPIC_BASE_URL="$3"
export CLAUDE_CODE_MAX_OUTPUT_TOKENS=32000 BASH_MAX_TIMEOUT_MS=600000
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1 GIT_TERMINAL_PROMPT=0
export GIT_AUTHOR_NAME=Bulkhead GIT_AUTHOR_EMAIL=bulkhead@localhost
export GIT_COMMITTER_NAME=Bulkhead GIT_COMMITTER_EMAIL=bulkhead@localhost
# The guest is the wall, so Claude Code asks for no permission inside it. The two
# tools it may not use need a website or a server the gateway refuses.
exec claude -p --model "$4" --dangerously-skip-permissions --disallowedTools WebSearch WebFetch \
	--output-format stream-json --verbose --append-system-prompt \
	"You work in a throwaway virtual machine that reaches no website. When you are done, every change to the files of this Git project is taken out as one patch for its owner to review, committed or not. Nothing else leaves, so there is nowhere to push."
