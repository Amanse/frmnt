# frmnt Homebrew tap

First-party binary formula for [frmnt](https://github.com/Amanse/frmnt), a declarative package and development environment manager for Apple Silicon macOS 14 or newer.

## Install and update

After reviewing the tap, run:

```sh
brew tap Amanse/frmnt
brew install Amanse/frmnt/frmnt
frmnt version
```

If Homebrew requires explicit trust for the formula, review it first and then use `brew trust --formula Amanse/frmnt/frmnt`.

Homebrew manages this executable. Use `brew upgrade Amanse/frmnt/frmnt` for updates and `brew uninstall Amanse/frmnt/frmnt` to remove the executable. The formula installs frmnt itself and any license documentation packaged with the binary. The frmnt command's package manifests and runtime state have their own lifecycle under explicit frmnt commands.

For the signed frmnt-managed installation and its separate PATH setup, see the [upstream installation guide](https://github.com/Amanse/frmnt#install).

## Formula updates

Formula update pull requests originate in the [frmnt source repository](https://github.com/Amanse/frmnt). The upstream updater authenticates the published release and checks the exact archive SHA-256 before generating the formula. The validation workflow checks the candidate again and exercises the Homebrew lifecycle on a disposable Apple Silicon runner. Review the workflow result and the formula diff before merging.

The project and formula are available under the [MIT license](https://github.com/Amanse/frmnt/blob/main/LICENSE).
