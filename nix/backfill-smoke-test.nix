{ pkgs, backfill }:
pkgs.runCommand "arabica-backfill-smoke-check" { nativeBuildInputs = [ pkgs.python3 ]; } ''
  export HOME="$TMPDIR"
  python ${./backfill-smoke-test.py} ${backfill}/bin/arabica-backfill
  touch "$out"
''
