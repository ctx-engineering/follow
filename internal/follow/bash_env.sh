# Parent-shell routing synchronization, independent of recording callbacks.
# Values are NUL-delimited data; no generated shell program is evaluated.
declare -A __follow_env_old=() __follow_env_present=() __follow_env_export=()
declare -A __follow_env_value=() __follow_env_op=() __follow_env_skip=()
__follow_env_revision=''
__follow_env_sync() {
    local saved_status=$1 revision key op value declaration flags exported current owned
    local outcome=applied
    local -a rows=()
    if [[ -x $__follow_runtime/recorder ]]; then
        mapfile -d '' -t rows < <("$__follow_runtime/recorder" _env-read "$__follow_session_runtime" 2>/dev/null)
    else
        # Losing runtime files does not prove the proxy has stopped.
        return "$saved_status"
    fi
    ((${#rows[@]})) || return "$saved_status"
    revision=${rows[0]}
    [[ $revision == "$__follow_env_revision" ]] && return "$saved_status"
    # Restore the old assignment only while Follow still owns its exact value.
    for key in "${!__follow_env_op[@]}"; do
        declaration=$(declare -p "$key" 2>/dev/null) || declaration=''
        flags=${declaration#declare -}; flags=${flags%% *}
        exported=0; [[ $flags == *x* ]] && exported=1
        owned=0
        if [[ ${__follow_env_op[$key]} == unset && ! -v $key ]]; then owned=1
        elif [[ ${__follow_env_op[$key]} == set && -v $key && ${!key} == "${__follow_env_value[$key]}" && $exported == 1 ]]; then owned=1; fi
        if [[ $owned == 1 && $flags != *[raniA]* ]]; then
            if [[ ${__follow_env_present[$key]} == 1 ]]; then
                printf -v "$key" '%s' "${__follow_env_old[$key]}"
                if [[ ${__follow_env_export[$key]} == 1 ]]; then export "$key"; else export -n "$key"; fi
            else unset "$key"; fi
        else
            __follow_env_skip[$key]=1
        fi
    done
    __follow_env_old=() __follow_env_present=() __follow_env_export=() __follow_env_value=() __follow_env_op=()
    if ((${#rows[@]} == 1)); then __follow_env_skip=(); fi
    local index
    for ((index=1; index+2<${#rows[@]}; index+=3)); do
        key=${rows[index]} op=${rows[index+1]} value=${rows[index+2]}
        [[ $key =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
        declaration=$(declare -p "$key" 2>/dev/null) || declaration=''
        flags=${declaration#declare -}; flags=${flags%% *}
        if [[ ${__follow_env_skip[$key]:-0} == 1 || $flags == *[raniA]* ]]; then
            printf 'follow: routing variable %s left unchanged (readonly, special type, or user override)\n' "$key" >&2
            outcome=conflict; continue
        fi
        __follow_env_old[$key]=${!key-}
        __follow_env_present[$key]=0; [[ -v $key ]] && __follow_env_present[$key]=1
        __follow_env_export[$key]=0; [[ $flags == *x* ]] && __follow_env_export[$key]=1
        __follow_env_op[$key]=$op __follow_env_value[$key]=$value
        if [[ $op == set ]]; then printf -v "$key" '%s' "$value"; export "$key"; else unset "$key"; fi
    done
    __follow_env_revision=$revision
    {
        for key in "${!__follow_env_op[@]}"; do
            printf '%s\0%s\0%s\0%s\0%s\0%s\0%s\0' "$key" "${__follow_env_present[$key]}" "${__follow_env_export[$key]}" "${__follow_env_old[$key]}" "${__follow_env_op[$key]}" "${__follow_env_value[$key]}" ''
        done
    } | "$__follow_runtime/recorder" _env-save "$__follow_runtime" "$revision" "$outcome" >/dev/null 2>&1 || :
    return "$saved_status"
}
PROMPT_COMMAND+=('__follow_env_sync "$?"')
