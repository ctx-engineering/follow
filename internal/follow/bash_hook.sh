# Loaded after supported Bash initialization. Do not export callbacks to nested
# shells, overwrite DEBUG/EXIT traps, or alter the user's history policy.
if (( BASH_VERSINFO[0] < 5 )) || ! shopt -q promptvars ||
   [[ $(declare -p PROMPT_COMMAND PS0 2>/dev/null) =~ declare\ -[^[:space:]]*[rA] ]]; then
    printf '%s\0%s\0%s\0%s\0' "$PWD" '' 0 0 | "$__follow_runtime/recorder" _hook "$__follow_runtime" gap 0 >/dev/null 2>&1
    return 0
fi

__follow_emit() {
    local phase=$1 status=$2 history='' enabled=0
    local LC_ALL=C
    [[ ${__follow_disabled:-0} == 1 ]] && return 1
    if [[ $phase == ready || $phase == start ]]; then
        if [[ -o history ]]; then enabled=1; fi
        history=$(HISTTIMEFORMAT= builtin history 1)
        # Very long submissions retain status/cwd but never a truncated command.
        if (( ${#history} > 8192 )); then history=''; enabled=0; fi
    fi
    builtin printf '%s\0%s\0%s\0%s\0' "$PWD" "$history" "$enabled" "$__follow_sequence" |
        "$__follow_runtime/recorder" _hook "$__follow_runtime" "$phase" "$status" >/dev/null 2>&1
}

__follow_start() { __follow_emit start 0 || :; }
__follow_return() {
    local status=$1
    if [[ ${__follow_disabled:-0} != 1 ]]; then
        __follow_emit return "$status" || __follow_disabled=1
    fi
    return "$status"
}
__follow_ready() {
    local status=$1
    if [[ ${__follow_disabled:-0} != 1 ]]; then
        if [[ $PS0 != *'$(__follow_start)'* ]] || ! shopt -q promptvars; then
            __follow_emit gap 0 || :
            __follow_disabled=1
        else
            __follow_emit ready 0 || __follow_disabled=1
        fi
    fi
    return "$status"
}

# PROMPT_COMMAND arrays preserve element boundaries, including multiline strings.
# The first callback returns the incoming status for existing prompt hooks; the
# last snapshots history after those hooks, so history edits cannot be mistaken
# for the next submitted command. PS0 runs in a subshell and prints no data.
PROMPT_COMMAND=('__follow_return "$?"' "${PROMPT_COMMAND[@]}" '__follow_ready "$?"')
__follow_empty='' __follow_sequence=0
# The empty substring increments in the parent shell while emitting no text.
# The shared sequence prevents a lost start from borrowing an older status.
PS0='${__follow_empty:$((__follow_sequence+=1)):0}$(__follow_start)'${PS0-}
