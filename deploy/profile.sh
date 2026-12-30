# 只对拼车账号的交互式登录显示，不影响 scp、sftp 和其他用户。
case $- in *i*)
  if [ "${UID:-0}" -ge 20000 ] && [ "${UID:-0}" -le 29999 ] && [ -t 1 ] && [ -x /usr/local/bin/usage ]; then /usr/local/bin/usage; fi ;;
esac
