# Written by scripts/cask. Do not edit: run "make cask VERSION=0.17.0" after a release.
cask "corectx" do
  arch arm: "arm64", intel: "amd64"
  os macos: "darwin", linux: "linux"

  version "0.17.0"
  sha256 arm:          "9b408b01fe5429de4e8515327cf1565ca03852a26d4fa764f171f2a14381485c",
         intel:        "d00911d1a6b5f137b421724f953d8f49de8e96b84fd3b10bb901e403ba1b3eed",
         arm64_linux:  "07e8474d91049ccff7ce3567152c4780bba4c2d417b3da2c003eb12c40ef4e00",
         x86_64_linux: "30d022ef9805921e5c354b3b6488bb958b617e46247e8735fd1402709e6c46af"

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
