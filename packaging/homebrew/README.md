# First-party Homebrew tap seed

The candidate formula at `Formula/frmnt.rb` pins the published signed v0.2.2 archive. The `tap-files` directory contains the end-user README and tap validation workflow to copy alongside it when preparing the public `Amanse/homebrew-frmnt` repository. The MIT license comes from the upstream repository root.

See [Homebrew distribution and release automation](../../docs/HOMEBREW-PACKAGING.md) for the verification process, staging commands, and credential setup. The checked-in candidate seeds the eventual tap. Later release updates generate pull requests against that tap from the verified latest release rather than changing the seed here.
