import { parsePull } from "../inbox/run";
import {
  LINES_NOUN,
  lastPrRepo,
  linesFigures,
  tileWords,
  trendWords,
  windowAboveGuideline,
} from "./format";
import { TrendArrow } from "./marks";
import { useWidth } from "./use-width";
import type { PR, Tile } from "./types";

const LABELS = ["trailing 30", "last 5", "last PR"];

type TilesProps = {
  tiles: Tile[];
  prs: PR[];
  bar: number;
  // Whether the row reaches 10px past the page's text on a phone, as the cards do.
  bleed?: boolean;
  // Words under the number at every width, as the drawing's under-thirty-PRs card has them.
  stacked?: boolean;
};

// The row width from which the three tiles sit side by side, and the width from
// which a tile has room for its words beside its number.
const THREE_UP_W = 408;
const BESIDE_W = 640;
// The width a tile's inside needs for its label at 13px; narrower tiles set it at 12px.
const ROOMY_INNER_W = 106;
const TILE_GAP_PX = 12;
const TILE_PAD_PX = 12;

// Tiles are the three windows the rate is read over: the number, the words that
// place it, which way it is heading and the lines it is made of. Only the
// trailing-window number is coloured, and only once its window is full and above the
// guideline, and it then carries the words "above <guideline>" beside it (the
// guideline the page was served, 20%); the arrow has its own words, so colour is
// never alone.
// The tiles are one height, whatever each holds.
export function Tiles({ tiles, prs, bar, bleed = true, stacked = false }: TilesProps) {
  const { ref, width } = useWidth<HTMLDivElement>();
  const beside = width >= BESIDE_W && !stacked;
  const threeUp = width >= THREE_UP_W;
  const columns = threeUp ? "grid-cols-3" : "grid-cols-1";
  const tileWidth = threeUp ? (width - 2 * TILE_GAP_PX) / 3 : width;
  const roomy = beside || tileWidth - 2 * TILE_PAD_PX >= ROOMY_INNER_W;
  return (
    <div ref={ref} className={bleed ? "max-sm:-mx-2.5" : undefined}>
      {width > 0 && (
        <ul className={`grid auto-rows-fr ${columns} ${beside ? "gap-6" : "gap-3"}`}>
          {tiles.map((tile, i) => (
            <TileCard
              key={LABELS[i]}
              label={LABELS[i] ?? ""}
              tile={tile}
              index={i}
              bar={bar}
              prs={prs}
              beside={beside}
              roomy={roomy}
            />
          ))}
        </ul>
      )}
    </div>
  );
}

type TileCardProps = {
  label: string;
  tile: Tile;
  index: number;
  bar: number;
  prs: PR[];
  beside: boolean;
  roomy: boolean;
};

function TileCard({ label, tile, index, bar, prs, beside, roomy }: TileCardProps) {
  const words = tileWords(tile, index, bar);
  const hot = index === 0 && windowAboveGuideline(tile, bar);
  const trend = trendWords(tile);
  const lines = linesFigures(tile);
  const lastPR = index === 2 ? tile.prs[0] : undefined;
  const number = (
    <span
      className={`font-mono text-hero font-semibold ${hot ? "text-defer" : "text-ink"}`}
      data-number=""
      data-rate={tile.rate_value ?? undefined}
    >
      {tile.rate}
    </span>
  );
  const link = lastPR === undefined ? null : <PRLink pr={lastPR} prs={prs} />;
  return (
    <li
      className={`rounded-tile border border-hair bg-card pt-4 pb-3 ${beside ? "px-5" : "px-3"}`}
      data-tile={label}
    >
      {/* One line at every tile width the row allows: three tiles need 120px each. */}
      <h3
        className={`font-mono font-semibold whitespace-nowrap text-ink2 uppercase ${roomy ? "text-label tracking-[1.4px]" : "text-cap tracking-[1px]"}`}
      >
        {label}
      </h3>
      {beside ? (
        <p className="mt-3 flex flex-wrap items-baseline gap-x-3.5 gap-y-1">
          {number}
          {words !== null && <span className="text-body font-semibold text-ink">{words}</span>}
        </p>
      ) : (
        <div className="mt-3">
          <p className="break-all">{number}</p>
          {words !== null && <p className="mt-1 text-label font-semibold text-ink">{words}</p>}
        </div>
      )}
      {(trend !== null || lines !== null) &&
        (beside ? (
          <div className="mt-2 flex items-start gap-2 text-label">
            {trend !== null && (
              <span className="mt-[3px] shrink-0">
                <TrendArrow direction={tile.trend} />
              </span>
            )}
            <p className="flex min-w-0 flex-wrap items-baseline gap-x-3">
              {trend !== null && <span className="font-semibold text-ink">{trend}</span>}
              {lines !== null && <span className="text-muted">{`${lines} ${LINES_NOUN}`}</span>}
            </p>
          </div>
        ) : (
          <div className="mt-2 text-label">
            {trend !== null && (
              <div className="flex items-start gap-2">
                <span className="mt-[3px] shrink-0">
                  <TrendArrow direction={tile.trend} />
                </span>
                <div className="min-w-0">
                  <TrendLines words={trend} />
                </div>
              </div>
            )}
            {lines !== null && (
              // Under the trend, 5.5px over two 14px rows is one 19.5px row of its text plus
              // the drawing's 14px step, so every tile in the row grows by 14px alike. With
              // no trend, 3px puts the first row on the trend's first baseline, as drawn.
              <p
                className={`${trend === null ? "pt-[3px]" : "pt-[5.5px]"} text-micro leading-[14px] text-muted`}
              >
                <span className="block">{lines}</span>
                <span className="block">{LINES_NOUN}</span>
              </p>
            )}
          </div>
        ))}
      {/* The link is the tile's last row at every width, under the arrow row. */}
      {link !== null && <p className={beside ? "mt-2.5" : "mt-1.5"}>{link}</p>}
    </li>
  );
}

// TrendLines sets a tile's arrow words over two lines where the tile is narrow:
// the direction, then "from 14.1%".
function TrendLines({ words }: { words: string }) {
  const space = words.indexOf(" ");
  if (space < 0) {
    return <p className="font-semibold text-ink">{words}</p>;
  }
  return (
    <p className="font-semibold text-ink">
      <span className="block">{words.slice(0, space)}</span>
      <span className="block">{words.slice(space + 1)}</span>
    </p>
  );
}

// PRLink opens the PR the last-PR tile is about, as a 44px target; the PR's
// address is checked before it is a link, and a PR the list does not carry is
// plain text.
function PRLink({ pr, prs }: { pr: number; prs: PR[] }) {
  // The newest PR leads the list, whatever repository it is in: a number alone
  // does not say which.
  const newest = prs[0];
  const url = newest?.pr === pr ? newest.pr_url : "";
  const repo = lastPrRepo(prs, pr);
  const where = repo === null ? null : <RepoLine repo={repo} />;
  if (parsePull(url) === null) {
    return (
      <span className="text-body font-semibold text-ink2">
        #{pr}
        {where}
      </span>
    );
  }
  return (
    <a
      href={url}
      target="_blank"
      rel="noopener noreferrer"
      className="inline-flex min-h-11 min-w-11 max-w-full flex-col items-start justify-center rounded-control -ml-1 pl-1 text-body font-semibold text-accent underline"
    >
      #{pr}
      {where}
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

// RepoLine names the PR's repository under its number. A narrow tile breaks it
// after the "/", so the owner and the name each stay whole where they fit.
function RepoLine({ repo }: { repo: string }) {
  const slash = repo.indexOf("/") + 1;
  return (
    <span className="block font-mono text-micro font-normal wrap-break-word">
      {repo.slice(0, slash)}
      <wbr />
      {repo.slice(slash)}
    </span>
  );
}
