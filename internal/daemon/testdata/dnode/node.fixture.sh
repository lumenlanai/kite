#!/bin/sh
if [ "$1" = "-e" ]; then
  printf v24.11.1
else
  test -f "$1" || exit 7
  test "$2" = --version || exit 8
  test -n "$DSH_HOME" || exit 9
  printf 0.2.1-rc.2
fi
