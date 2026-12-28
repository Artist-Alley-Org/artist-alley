// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom
//
// Builds a real, minimal EPUB in-process, for #1417's spec.
//
// ## Why it is BUILT and not a checked-in file
//
// The same reason glb-fixture.ts gives: storage is content-addressed and
// the dogfood database persists between runs, so a file on disk uploads
// once and deduplicates forever after. Every call embeds a nonce in the
// package identifier, so each run produces a genuinely new object that
// the ebook worker has to process from scratch.
//
// ## Why not a seeded epub
//
// The suite runs against more than one corpus (the coding stack's deep
// seed and CI's shallow one), and a spec that reaches for "some epub
// that is already there" is a spec that skips wherever there is none.
// Building the member here is what makes the case run everywhere.
//
// ## The container
//
// An EPUB is a ZIP: `mimetype` first and STORED (no compression), then
// META-INF/container.xml pointing at the package document, then the
// package document (OPF) and one XHTML chapter. Every entry is stored,
// which keeps this a few dozen lines and needs nothing beyond node's
// own crc32. preview/epub.go opens it with Go's archive/zip, reads
// container.xml, parses the OPF and marks the asset ready, cover or no
// cover; there is deliberately no cover, so the only raster on the post
// is the PNG the spec puts beside it.
//
// ## The cover variant (#856)
//
// buildCoverEpub is the shape real books have and the minimal one does
// not: the package document in OEBPS/, chapters one level down in
// OEBPS/text/, and the cover image in OEBPS/images/ under a name that
// must be percent-encoded, referenced from the first chapter as
// `../images/...`. The image is a real PNG encoded here, so there is no
// binary in the repository. buildMinimalEpub is unchanged.
//
// Its options add pages that are genuinely EMPTY markup (a head with a
// title and styles, a body of an empty div, a comment, whitespace and a
// non-breaking space): `leadingEmpty` puts that many before the cover,
// and `emptyOnly` makes a book of nothing else. With no options the
// bytes are the same shape as before.

import zlib from 'node:zlib';

interface Entry {
  name: string;
  data: Buffer;
}

function dosTime(): { time: number; date: number } {
  // A fixed timestamp; the nonce is what makes the bytes differ.
  return { time: (12 << 11) | (0 << 5) | 0, date: ((2026 - 1980) << 9) | (1 << 5) | 1 };
}

/** A ZIP with every entry STORED, written by hand. */
function storedZip(entries: Entry[]): Buffer {
  const { time, date } = dosTime();
  const locals: Buffer[] = [];
  const centrals: Buffer[] = [];
  let offset = 0;
  for (const e of entries) {
    const name = Buffer.from(e.name, 'utf8');
    const crc = zlib.crc32(e.data) >>> 0;
    const local = Buffer.alloc(30);
    local.writeUInt32LE(0x04034b50, 0);
    local.writeUInt16LE(20, 4); // version needed
    local.writeUInt16LE(0, 6); // flags
    local.writeUInt16LE(0, 8); // method: stored
    local.writeUInt16LE(time, 10);
    local.writeUInt16LE(date, 12);
    local.writeUInt32LE(crc, 14);
    local.writeUInt32LE(e.data.length, 18);
    local.writeUInt32LE(e.data.length, 22);
    local.writeUInt16LE(name.length, 26);
    local.writeUInt16LE(0, 28);
    const central = Buffer.alloc(46);
    central.writeUInt32LE(0x02014b50, 0);
    central.writeUInt16LE(20, 4); // version made by
    central.writeUInt16LE(20, 6); // version needed
    central.writeUInt16LE(0, 8);
    central.writeUInt16LE(0, 10);
    central.writeUInt16LE(time, 12);
    central.writeUInt16LE(date, 14);
    central.writeUInt32LE(crc, 16);
    central.writeUInt32LE(e.data.length, 20);
    central.writeUInt32LE(e.data.length, 24);
    central.writeUInt16LE(name.length, 28);
    central.writeUInt16LE(0, 30); // extra
    central.writeUInt16LE(0, 32); // comment
    central.writeUInt16LE(0, 34); // disk
    central.writeUInt16LE(0, 36); // internal attrs
    central.writeUInt32LE(0, 38); // external attrs
    central.writeUInt32LE(offset, 42);
    locals.push(local, name, e.data);
    centrals.push(central, name);
    offset += local.length + name.length + e.data.length;
  }
  const centralStart = offset;
  const centralBytes = centrals.reduce((n, b) => n + b.length, 0);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(0, 4);
  end.writeUInt16LE(0, 6);
  end.writeUInt16LE(entries.length, 8);
  end.writeUInt16LE(entries.length, 10);
  end.writeUInt32LE(centralBytes, 12);
  end.writeUInt32LE(centralStart, 16);
  end.writeUInt16LE(0, 20);
  return Buffer.concat([...locals, ...centrals, end]);
}

export interface EpubFixture {
  bytes: Buffer;
  nonce: string;
}

/**
 * A valid EPUB 3 with one chapter and no cover. `title` is the Dublin
 * Core title in the package document; keep it free of kind words, the
 * same rule the asset's own title follows.
 */
export function buildMinimalEpub(title: string): EpubFixture {
  const nonce = `${Date.now()}-${Math.random().toString(36).slice(2)}`;
  const xml = (s: string) => Buffer.from(s.trim() + '\n', 'utf8');
  const entries: Entry[] = [
    { name: 'mimetype', data: Buffer.from('application/epub+zip', 'ascii') },
    {
      name: 'META-INF/container.xml',
      data: xml(`
<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`),
    },
    {
      name: 'OEBPS/content.opf',
      data: xml(`
<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="uid">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:identifier id="uid">urn:uuid:aa-1417-${nonce}</dc:identifier>
    <dc:title>${title}</dc:title>
    <dc:language>en</dc:language>
  </metadata>
  <manifest>
    <item id="ch1" href="chapter1.xhtml" media-type="application/xhtml+xml"/>
  </manifest>
  <spine>
    <itemref idref="ch1"/>
  </spine>
</package>`),
    },
    {
      name: 'OEBPS/chapter1.xhtml',
      data: xml(`
<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
  <head><title>${title}</title></head>
  <body><p>${title}</p></body>
</html>`),
    },
  ];
  return { bytes: storedZip(entries), nonce };
}

/** A real RGB PNG, encoded in-process. `seed` goes into a tEXt chunk so
 *  each run stores a new object. */
export function encodePng(width: number, height: number, seed: string): Buffer {
  const raw = Buffer.alloc((width * 3 + 1) * height);
  let at = 0;
  for (let y = 0; y < height; y++) {
    raw[at++] = 0; // filter: none
    for (let x = 0; x < width; x++) {
      raw[at++] = (x * 7) & 255;
      raw[at++] = (y * 5) & 255;
      raw[at++] = 120;
    }
  }
  const chunk = (type: string, data: Buffer): Buffer => {
    const body = Buffer.concat([Buffer.from(type, 'ascii'), data]);
    const len = Buffer.alloc(4);
    len.writeUInt32BE(data.length);
    const crc = Buffer.alloc(4);
    crc.writeUInt32BE(zlib.crc32(body) >>> 0);
    return Buffer.concat([len, body, crc]);
  };
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8; // bit depth
  ihdr[9] = 2; // colour type: RGB
  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    chunk('IHDR', ihdr),
    chunk('tEXt', Buffer.from(`Comment\0${seed}`, 'latin1')),
    chunk('IDAT', zlib.deflateSync(raw)),
    chunk('IEND', Buffer.alloc(0)),
  ]);
}

export interface CoverEpubFixture extends EpubFixture {
  /** The cover image's zip member path, unescaped. */
  coverZipPath: string;
  cover: { bytes: Buffer; width: number; height: number };
  /** Text that appears only in each text chapter, in spine order after the cover. */
  chapterTexts: string[];
  /** Spine entries, in order: 'empty', 'cover' or 'text'. */
  spineKinds: Array<'empty' | 'cover' | 'text'>;
}

export interface CoverEpubOptions {
  /** Empty-markup pages before the cover page. */
  leadingEmpty?: number;
  /** A book of `chapters` empty pages and nothing else (no cover page, no text). */
  emptyOnly?: boolean;
}

/** One page of markup that renders nothing. */
function emptyPage(n: number): Buffer {
  return Buffer.from(`<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
  <head><title>Blank ${n}</title><style>.blank { page-break-after: always; }</style></head>
  <body>
    <!-- intentionally blank page ${n} -->
    <div class="blank">   </div>
    <p>&#160;</p>
  </body>
</html>
`, 'utf8');
}

/**
 * A valid EPUB 3 whose first spine entry is a cover page: OPF in OEBPS/,
 * chapters in OEBPS/text/, the cover in OEBPS/images/ as
 * "cover art 1.png" (a space, so the chapter's reference is
 * percent-encoded). Then `chapters` plain text chapters.
 */
export function buildCoverEpub(title: string, chapters = 2, opts: CoverEpubOptions = {}): CoverEpubFixture {
  const nonce = `${Date.now()}-${Math.random().toString(36).slice(2)}`;
  const xml = (str: string) => Buffer.from(str.trim() + '\n', 'utf8');
  const coverName = 'cover art 1.png';
  const width = 160;
  const height = 240;
  const png = encodePng(width, height, nonce);
  const emptyOnly = !!opts.emptyOnly;
  const leading = emptyOnly ? chapters : Math.max(0, opts.leadingEmpty ?? 0);
  const chapterTexts = emptyOnly ? [] : Array.from({ length: chapters }, (_, i) => `Chapter ${i + 1} line ${nonce}`);
  const blanks = Array.from({ length: leading }, (_, i) => i + 1);
  const items = [
    ...blanks.map((n) => `<item id="blank${n}" href="text/blank${n}.xhtml" media-type="application/xhtml+xml"/>`),
    ...(emptyOnly ? [] : [`<item id="cover" href="text/cover.xhtml" media-type="application/xhtml+xml"/>`]),
    ...chapterTexts.map((_, i) => `<item id="ch${i + 1}" href="text/ch${i + 1}.xhtml" media-type="application/xhtml+xml"/>`),
    `<item id="cover-image" href="images/${coverName}" media-type="image/png" properties="cover-image"/>`,
  ];
  const spine = [
    ...blanks.map((n) => `<itemref idref="blank${n}"/>`),
    ...(emptyOnly ? [] : ['<itemref idref="cover"/>']),
    ...chapterTexts.map((_, i) => `<itemref idref="ch${i + 1}"/>`),
  ];
  const spineKinds: CoverEpubFixture['spineKinds'] = [
    ...blanks.map(() => 'empty' as const),
    ...(emptyOnly ? [] : ['cover' as const]),
    ...chapterTexts.map(() => 'text' as const),
  ];
  const entries: Entry[] = [
    { name: 'mimetype', data: Buffer.from('application/epub+zip', 'ascii') },
    {
      name: 'META-INF/container.xml',
      data: xml(`
<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`),
    },
    {
      name: 'OEBPS/content.opf',
      data: xml(`
<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="uid">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:identifier id="uid">urn:uuid:aa-856-${nonce}</dc:identifier>
    <dc:title>${title}</dc:title>
    <dc:language>en</dc:language>
    <meta name="cover" content="cover-image"/>
  </metadata>
  <manifest>
    ${items.join('\n    ')}
  </manifest>
  <spine>
    ${spine.join('\n    ')}
  </spine>
</package>`),
    },
    ...blanks.map((n) => ({ name: `OEBPS/text/blank${n}.xhtml`, data: emptyPage(n) })),
    {
      name: 'OEBPS/text/cover.xhtml',
      data: xml(`
<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
  <head><title>Cover</title></head>
  <body><div><img src="../images/${encodeURIComponent(coverName)}" alt="Cover"/></div></body>
</html>`),
    },
    ...chapterTexts.map((text, i) => ({
      name: `OEBPS/text/ch${i + 1}.xhtml`,
      data: xml(`
<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml">
  <head><title>Chapter ${i + 1}</title></head>
  <body><h1>Chapter ${i + 1}</h1><p>${text}</p></body>
</html>`),
    })),
    { name: `OEBPS/images/${coverName}`, data: png },
  ];
  return {
    bytes: storedZip(entries),
    nonce,
    coverZipPath: `OEBPS/images/${coverName}`,
    cover: { bytes: png, width, height },
    chapterTexts,
    spineKinds,
  };
}
