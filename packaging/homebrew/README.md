# First-party Homebrew tap

The live tap is [Amanse/homebrew-frmnt](https://github.com/Amanse/homebrew-frmnt). Its formula is updated through verified pull requests generated from published signed releases by the upstream `homebrew-tap-update.yml` workflow.

The checked-in formula at `Formula/frmnt.rb` is the initial v0.2.2 tap seed retained as a test fixture. The `tap-files` directory contains the end-user README and tap validation workflow used by the live repository; the MIT license comes from the upstream repository root.

See [Homebrew distribution and release automation](../../docs/HOMEBREW-PACKAGING.md) for the verification process and release automation. Later release updates generate pull requests against the live tap from the verified latest release rather than changing the seed here.
