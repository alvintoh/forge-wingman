import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import {
  RouterProvider,
  createRootRoute,
  createRoute,
  createRouter,
  redirect,
} from "@tanstack/react-router";
import { Autonomy } from "./pages/autonomy";
import { Configuration } from "./pages/config";
import { Inbox } from "./pages/overview";
import { Plans } from "./pages/plans";
import { Root } from "./pages/root";
import { Run } from "./pages/run";
import { Stats } from "./pages/stats";
import { validateProjectSearch } from "./project-search";
import "./index.css";

const rootRoute = createRootRoute({ component: Root });

// The Overview holds `/` and `/projects`, which opens it with the Projects modal open: one layout
// for both, so moving between them keeps the page mounted and the modal closes in place.
const overviewRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: "overview",
  validateSearch: validateProjectSearch,
  component: Inbox,
});

const inboxRoute = createRoute({
  getParentRoute: () => overviewRoute,
  path: "/",
});

const projectsRoute = createRoute({
  getParentRoute: () => overviewRoute,
  // PROJECTS_PATH in projects-modal-state.ts, spelt out because tools/shots/router.ts reads the
  // router's paths as literals.
  path: "/projects",
});

const runRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/runs/$runId",
  component: Run,
});

const statsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/stats",
  validateSearch: validateProjectSearch,
  component: Stats,
});

const configRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/config",
  validateSearch: validateProjectSearch,
  component: Configuration,
});

// The settings pages Configuration replaced send an old link on to it.
function toConfig(): never {
  throw redirect({ to: "/config", replace: true });
}

const providersRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/providers",
  beforeLoad: toConfig,
});

const peakRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/peak",
  beforeLoad: toConfig,
});

const autonomyRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/autonomy",
  validateSearch: validateProjectSearch,
  component: Autonomy,
});

const plansRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/plans",
  component: Plans,
});

const router = createRouter({
  routeTree: rootRoute.addChildren([
    overviewRoute.addChildren([inboxRoute, projectsRoute]),
    runRoute,
    statsRoute,
    configRoute,
    providersRoute,
    peakRoute,
    autonomyRoute,
    plansRoute,
  ]),
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <RouterProvider router={router} />
  </StrictMode>,
);
