// Serves scripts/install.sh from this checkout at /install, so the install
// command on the site runs the installer from the same commit as the site.
// Content-Type and caching are set in public/_headers.
import type { APIRoute } from "astro";
import script from "../../../scripts/install.sh?raw";

export const GET: APIRoute = () => new Response(script);
