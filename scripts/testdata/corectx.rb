# Written by scripts/cask. Do not edit: run "make cask VERSION=1.2.3" after a release.
cask "corectx" do
  arch arm: "arm64", intel: "amd64"
  os macos: "darwin", linux: "linux"

  version "1.2.3"
  sha256 arm:          "2222222222222222222222222222222222222222222222222222222222222222",
         intel:        "1111111111111111111111111111111111111111111111111111111111111111",
         arm64_linux:  "4444444444444444444444444444444444444444444444444444444444444444",
         x86_64_linux: "3333333333333333333333333333333333333333333333333333333333333333"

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
