# Written by scripts/cask. Do not edit: run "make cask VERSION=0.18.0" after a release.
cask "corectx" do
  arch arm: "arm64", intel: "amd64"
  os macos: "darwin", linux: "linux"

  version "0.18.0"
  sha256 arm:          "52c4a2235e414a1aebbf04cca83965851d4cfa7c6dcde573f25b9abb1592cd7d",
         intel:        "c4b2228d8c9d2d36194a49003df91c244e2bc4554fa26ea52c858888940179d7",
         arm64_linux:  "5db2db871fbaee731f8d6e7994bea6faeeef9fe44fa4c54f1699b33f19f65e34",
         x86_64_linux: "eebaa4ab3dd26f5a26936239e61ae7517cc2d8e7db9a51ab7c22d5a985fdbbe8"

  url "https://github.com/benkelly/corectx/releases/download/v#{version}/corectx_#{version}_#{os}_#{arch}.tar.gz"
  name "corectx"
  desc "Turn crash dumps into context an AI can use"
  homepage "https://github.com/benkelly/corectx"

  livecheck do
    url :url
    strategy :github_latest
  end

  binary "corectx"

  postflight_steps do
    on_macos do
      # The binary has no Apple signature. Without this, Gatekeeper refuses to start it.
      run "/usr/bin/xattr",
          args:         ["-dr", "com.apple.quarantine", "{{staged_path}}/corectx"],
          must_succeed: false
    end
  end
end
