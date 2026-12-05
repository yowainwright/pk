# pk terminal lifecycle plugin for zsh.

_pk_context() {
  local iterm_session_id="${ITERM_SESSION_ID:-}"
  typeset -g _pk_command_active=0
  typeset -g _pk_tab_id="${PK_TAB_ID:-${ITERM_SESSION_ID:-${TERM_SESSION_ID:-}}}"
  typeset -g _pk_window_id="${PK_WINDOW_ID:-${iterm_session_id%%t*}}"
  typeset -g _pk_agent_session_id="${PK_AGENT_SESSION_ID:-}"
  typeset -g _pk_user_session_id="${PK_USER_SESSION_ID:-}"
}

_pk_optional_arg() {
  local name="${1:?}"
  local value="${2:-}"
  [[ -n "$value" ]] || return 0
  args+=("$name" "$value")
}

_pk_emit() {
  [[ -r "$_pk_plugin" ]] || return 0
  local kind="${1:?}"
  local exit_code="${2:-}"
  local args
  args=(
    __session
    --kind "$kind"
    --source zsh
    --terminal-session-id "$PK_TERMINAL_SESSION_ID"
    --shell-pid "$$"
    --parent-pid "$PPID"
    --cwd "$PWD"
  )
  _pk_emit_context "$exit_code"
  "$_pk_bin" "${args[@]}" >/dev/null 2>&1
}

_pk_emit_context() {
  local exit_code="${1:-}"
  _pk_optional_arg --tab-id "$_pk_tab_id"
  _pk_optional_arg --window-id "$_pk_window_id"
  _pk_optional_arg --agent-session-id "$_pk_agent_session_id"
  _pk_optional_arg --user-session-id "$_pk_user_session_id"
  _pk_optional_arg --exit-code "$exit_code"
}

_pk_preexec() {
  _pk_command_active=1
  _pk_emit command.start
}

_pk_finish_command() {
  local exit_code="${1:?}"
  [[ "$_pk_command_active" = "1" ]] || return 0
  _pk_emit command.finish "$exit_code"
  _pk_command_active=0
}

_pk_precmd() {
  local exit_code="$?"
  _pk_finish_command "$exit_code"
  _pk_emit session.inactive
}

_pk_zshexit() {
  _pk_emit session.stop
}

_pk_setup() {
  [[ -o interactive ]] || return 0
  [[ -z "${PK_DISABLE_SESSION:-}" ]] || return 0
  typeset -g _pk_bin=__PK_EXECUTABLE__
  typeset -g _pk_plugin="$HOME/.config/pk/shell/pk.zsh"
  _pk_check_once
  [[ -x "$_pk_bin" ]] || return 0
  _pk_track_session
}

_pk_check_once() {
  [[ "${_pk_check_pid:-}" != "$$" ]] || return 0
  typeset -g _pk_check_pid="$$"
  setopt localoptions nobgnice
  _pk_check &!
}

_pk_check() {
  [[ -r "$_pk_plugin" ]] || return 0
  "$_pk_bin" __check >/dev/null 2>&1 && return 0
  [[ -r "$_pk_plugin" ]] || return 0
  print -u2 -r -- "pk: background cleanup needs attention; run pk status"
}

_pk_track_session() {
  [[ -z "${PK_TERMINAL_SESSION_ID:-}" ]] || return 0
  autoload -Uz add-zsh-hook || return 0
  PK_TERMINAL_SESSION_ID="$("$_pk_bin" __session-id 2>/dev/null)"
  export PK_TERMINAL_SESSION_ID
  [[ -n "${PK_TERMINAL_SESSION_ID:-}" ]] || return 0
  _pk_context
  _pk_emit session.start
  add-zsh-hook preexec _pk_preexec
  add-zsh-hook precmd _pk_precmd
  add-zsh-hook zshexit _pk_zshexit
}

_pk_setup
