// A refusal of the site-mode contract with its message in plain words, so
// the place next to the field says what to do (site/model siteErrorText).

import { ApiError } from "../../api/client";
import { siteErrorText, type ErrorNames } from "./model";

/** e with the plain-words message when it is a site-mode refusal; e itself otherwise. */
export function plainSiteError(e: ApiError, names: ErrorNames = {}): ApiError {
  const text = siteErrorText(e, names);
  if (!text || text === e.message) return e;
  return new ApiError(e.code, text, e.status, { ...(e.field !== undefined ? { field: e.field } : {}), ...(e.details !== undefined ? { details: e.details } : {}), cause: e });
}
