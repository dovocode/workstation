use std::fs;
use zed_extension_api::{self as zed, settings::LspSettings, LanguageServerId, Result};

const GITHUB_REPO: &str = "dovocode/workstation";
const LANGUAGE_SERVER_NAME: &str = "workstation";

struct WorkstationExtension {
    cached_binary_path: Option<String>,
}

fn release_asset_name(os: zed::Os, arch: zed::Architecture) -> Result<String> {
    let os_name = match os {
        zed::Os::Mac => "darwin",
        zed::Os::Linux => "linux",
        zed::Os::Windows => {
            return Err(
                "Prebuilt workstation binaries are only published for macOS and Linux. \
                 Configure lsp.workstation.binary.path in Zed settings."
                    .to_string(),
            );
        }
    };

    let arch_name = match arch {
        zed::Architecture::Aarch64 => "arm64",
        zed::Architecture::X8664 => "x64",
        zed::Architecture::X86 => {
            return Err(
                "Unsupported 32-bit architecture for workstation LSP. \
                 Configure lsp.workstation.binary.path in Zed settings."
                    .to_string(),
            );
        }
    };

    Ok(format!("workstation-{os_name}-{arch_name}"))
}

fn resolve_args(configured: Option<Vec<String>>) -> Vec<String> {
    match configured {
        Some(args) if !args.is_empty() => args,
        _ => vec!["lsp".to_string()],
    }
}

impl WorkstationExtension {
    fn language_server_binary_path(
        &mut self,
        language_server_id: &LanguageServerId,
        worktree: &zed::Worktree,
    ) -> Result<String> {
        if let Some(binary_settings) = LspSettings::for_worktree(LANGUAGE_SERVER_NAME, worktree)
            .ok()
            .and_then(|s| s.binary)
        {
            if let Some(path) = binary_settings.path {
                if !path.trim().is_empty() {
                    return Ok(path);
                }
            }
        }

        if let Some(path) = worktree.which("workstation") {
            return Ok(path);
        }

        if let Some(path) = &self.cached_binary_path {
            if fs::metadata(path).map_or(false, |stat| stat.is_file()) {
                return Ok(path.clone());
            }
        }

        zed::set_language_server_installation_status(
            language_server_id,
            &zed::LanguageServerInstallationStatus::CheckingForUpdate,
        );

        let release = zed::latest_github_release(
            GITHUB_REPO,
            zed::GithubReleaseOptions {
                require_assets: true,
                pre_release: false,
            },
        )?;

        let (platform, arch) = zed::current_platform();
        let asset_name = release_asset_name(platform, arch)?;

        let asset = release
            .assets
            .iter()
            .find(|asset| asset.name == asset_name)
            .ok_or_else(|| {
                format!(
                    "no release asset named {asset_name:?} found in {GITHUB_REPO} release {}",
                    release.version
                )
            })?;

        let version_dir = format!("workstation-{}", release.version);
        let binary_path = format!("{version_dir}/{asset_name}");

        if !fs::metadata(&binary_path).map_or(false, |stat| stat.is_file()) {
            zed::set_language_server_installation_status(
                language_server_id,
                &zed::LanguageServerInstallationStatus::Downloading,
            );

            fs::create_dir_all(&version_dir)
                .map_err(|e| format!("failed to create directory {version_dir:?}: {e}"))?;

            zed::download_file(
                &asset.download_url,
                &binary_path,
                zed::DownloadedFileType::Uncompressed,
            )
            .map_err(|e| format!("failed to download {asset_name}: {e}"))?;

            zed::make_file_executable(&binary_path)?;

            if let Ok(entries) = fs::read_dir(".") {
                for entry in entries.flatten() {
                    let entry_name = entry.file_name();
                    let name = entry_name.to_string_lossy();
                    if name.starts_with("workstation-") && name != version_dir {
                        let _ = fs::remove_dir_all(entry.path());
                    }
                }
            }
        }

        self.cached_binary_path = Some(binary_path.clone());
        Ok(binary_path)
    }
}

impl zed::Extension for WorkstationExtension {
    fn new() -> Self {
        Self {
            cached_binary_path: None,
        }
    }

    fn language_server_command(
        &mut self,
        language_server_id: &LanguageServerId,
        worktree: &zed::Worktree,
    ) -> Result<zed::Command> {
        let binary_settings = LspSettings::for_worktree(LANGUAGE_SERVER_NAME, worktree)
            .ok()
            .and_then(|s| s.binary);

        let command = self.language_server_binary_path(language_server_id, worktree)?;
        let args = resolve_args(binary_settings.as_ref().and_then(|b| b.arguments.clone()));

        let mut env = worktree.shell_env();
        if let Some(extra_env) = binary_settings.and_then(|b| b.env) {
            for (key, value) in extra_env {
                if let Some(existing) = env.iter_mut().find(|(k, _)| k == &key) {
                    existing.1 = value;
                } else {
                    env.push((key, value));
                }
            }
        }

        Ok(zed::Command { command, args, env })
    }
}

zed::register_extension!(WorkstationExtension);

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn release_asset_names_match_github_releases() {
        assert_eq!(
            release_asset_name(zed::Os::Mac, zed::Architecture::Aarch64).unwrap(),
            "workstation-darwin-arm64"
        );
        assert_eq!(
            release_asset_name(zed::Os::Mac, zed::Architecture::X8664).unwrap(),
            "workstation-darwin-x64"
        );
        assert_eq!(
            release_asset_name(zed::Os::Linux, zed::Architecture::Aarch64).unwrap(),
            "workstation-linux-arm64"
        );
        assert_eq!(
            release_asset_name(zed::Os::Linux, zed::Architecture::X8664).unwrap(),
            "workstation-linux-x64"
        );
        assert!(release_asset_name(zed::Os::Windows, zed::Architecture::X8664).is_err());
        assert!(release_asset_name(zed::Os::Linux, zed::Architecture::X86).is_err());
    }

    #[test]
    fn resolve_args_defaults_to_lsp() {
        assert_eq!(resolve_args(None), vec!["lsp".to_string()]);
        assert_eq!(resolve_args(Some(vec![])), vec!["lsp".to_string()]);
        assert_eq!(
            resolve_args(Some(vec!["lsp".to_string(), "--verbose".to_string()])),
            vec!["lsp".to_string(), "--verbose".to_string()]
        );
    }
}
