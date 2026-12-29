# Artist Alley

[![Latest release](https://img.shields.io/github/v/release/Artist-Alley-Org/artist-alley?sort=semver)](https://github.com/Artist-Alley-Org/artist-alley/releases/latest)
[![Documentation](https://img.shields.io/badge/docs-artist--alley.org-7c3aed)](https://artist-alley.org)
[![License](https://img.shields.io/badge/license-AGPL--3.0--only-blue)](LICENSE)

Art review should stay close to the work. Artist Alley gives game studios one place to post artwork, talk through changes, and find the finished piece later. It is self-hosted, so the studio keeps its own library.

**Artist Alley is in active, pre-1.0 development.** It is ready to explore and help shape, but not yet recommended for a production library. See the [latest release](https://github.com/Artist-Alley-Org/artist-alley/releases/latest) for what has shipped.

## What you can do today

- **Bring work together.** Upload images, video, audio, documents, sprite sheets, and 3D models. Keep a model's companion files with it, make posts and collections, and leave drafts until they are ready.
- **Review in context.** Leave threaded comments on posts and assets, browse the work in several views, and search across posts, artwork, and collections. Visibility rules carry through the feed and search results.
- **Describe work your way.** Studios can define their own metadata fields and vocabularies, then preview and apply edits across many files at once.
- **Run your own instance.** The app runs with PostgreSQL and local or S3-compatible storage.
- **Share work between studios.** Two instances can pair through [ArchivePub](docs/spec/federation/v1.md). Pairing alone shares nothing: each studio decides what to share, with whom, and can take it back. For a peer it trusts, a studio can also set a sharing policy that shares its whole library, one team's work, or the assets that match a rule, and keeps those shares current. A partner studio receives:
  - shared assets with their original files verified, along with new versions;
  - the title, description, rights and the origin's transfer record;
  - custom field values, once its own administrator has approved how they map.

  Likes and comments go both ways. Operators can pause, block, mute or filter what arrives, and can list their instance in an optional [directory](https://directory.artist-alley.org/) so other studios can find it.

The public [read-only demo](https://demo.artist-alley.org/) is a quick way to look around. Its sample artwork has different source licenses; see [the attributions](seed/ATTRIBUTIONS.md) before reusing any of it.

## A look inside

![An artwork post with its comments, metadata, and asset playlist](docs/screenshots/viewer-image.png)

![A studio's browse wall in the masonry view](docs/screenshots/browse-dark.png)

<details>
<summary>More views</summary>

![The 3D viewer with camera and lighting controls](docs/screenshots/viewer-3d.png)
![Video playback with timecode and frame controls](docs/screenshots/video-player.png)
![Sprite sheet viewer with per-frame slicing](docs/screenshots/sprite-viewer.png)

</details>

## Run it locally

You need Docker with Compose v2 and OpenSSL. From a fresh clone:

```bash
git clone https://github.com/Artist-Alley-Org/artist-alley.git
cd artist-alley
./scripts/bootstrap.sh
```

The script creates a local `.env` with fresh secrets, builds the app, starts the containers, and prints the address to open. With the supplied defaults, that is [localhost:8088](http://localhost:8088). On a fresh local development install, sign in as `admin` with password `ArtistAlleyMogul`.

To see what the containers are doing, run `docker compose logs -f`. Stop them with `docker compose down`; the named volumes keep your local data. This Compose setup is for local evaluation. For an instance other people will use, start with the [installation guide](docs/install/README.md) and change the development credentials and defaults.

## What comes next

The next release focuses on the asset viewer, media playback, and everyday UI polish. Optional viewer plugins, 3D tools, and shared media-processing workers have their own ongoing workstreams. The [roadmap](docs/roadmap.md) gives the direction without treating every planned feature as a date promise. [GitHub milestones](https://github.com/Artist-Alley-Org/artist-alley/milestones) track the current release scope.

## For contributors

The Go app serves the API and embeds the SvelteKit interface; PostgreSQL stores the library's records. The [developer documentation](https://artist-alley.org/docs/developers/) and [contributing guide](CONTRIBUTING.md) are the place to start. Please open an [issue](https://github.com/Artist-Alley-Org/artist-alley/issues) or [discussion](https://github.com/Artist-Alley-Org/artist-alley/discussions) before a large change.

## License

Artist Alley is [AGPL-3.0-only](LICENSE) and free to self-host. Commercial licensing and paid tiers are planned, but are not currently offered; [LICENSING.md](LICENSING.md) explains the current terms.
