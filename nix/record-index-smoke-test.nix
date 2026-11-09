{ pkgs, arabica-index }:
pkgs.runCommand "arabica-record-index-smoke-check" { nativeBuildInputs = [ pkgs.python3 ]; } ''
  python ${./record-index-smoke-test.py} ${arabica-index}/bin/arabica-index
  touch "$out"
''
