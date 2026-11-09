{ pkgs, tab }:
pkgs.runCommand "arabica-tab-smoke-check" { } ''
  ${pkgs.python3}/bin/python3 ${./tab-smoke-test.py} ${tab}/bin/tab
  touch "$out"
''
