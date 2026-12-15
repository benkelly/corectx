# Written by scripts/cask. Do not edit: run "make cask VERSION=0.16.1" after a release.
cask "corectx" do
  arch arm: "arm64", intel: "amd64"
  os macos: "darwin", linux: "linux"

  version "0.16.1"
  sha256 arm:          "43045a8b30bb748d5bffad8937790922337e7e789a9b834d8e7f8af892d8adbd",
         intel:        "83b44a9bfe2b2c6ebe2d96087d8e2ea5d72fde667ee4d72843ccfb7ba8f9f0da",
         arm64_linux:  "d122990cbbbaebcc694ad31a79fad9322ed0816159d56a190003f4d03b61612b",
         x86_64_linux: "153fb5b906b2d94aed1ffd809c8edeb563592b0b7a2d59c3dadb1a1442c89c0b"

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
