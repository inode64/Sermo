# bash completion for sermoctl: source <(sermoctl completion bash)
_sermoctl() {
    local line=${COMP_LINE:0:COMP_POINT} words
    read -ra words <<<"$line"
    [[ $line == *[[:space:]] ]] && words+=("")
    # Bash also splits words at ":" and "=", which service:watch and --option=value hold, and replaces only the
    # last part, $2: what comes before it is taken off the candidates.
    local typed=${words[-1]}
    mapfile -t COMPREPLY < <("$1" __complete "${words[@]:1}" 2>/dev/null)
    COMPREPLY=("${COMPREPLY[@]#"${typed%"$2"}"}")
}
complete -o default -F _sermoctl sermoctl
