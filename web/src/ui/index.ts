// Shared console design system. Import from "../ui".

import "./ui.css";
import { installFocusModality } from "./focusModality";

installFocusModality();

export {
  Card,
  DataTable,
  EventRow,
  EventStream,
  Kpi,
  KpiBand,
  PageHeader,
  RankedBars,
  Segmented,
  StatLine,
  StatusBadge,
  StatusDot,
  type CardProps,
  type Column,
  type DataTableProps,
  type KpiProps,
  type PageHeaderProps,
  type RankedItem,
  type SegOption,
  type StreamEvent,
  type Tone,
} from "./components";
export { PerformanceChart, type PerfMetric, type PerformanceChartProps } from "./PerformanceChart";
export { hugScale, pointAt, segments, ticks, utcClock, utcLabel, type Sample, type Scale } from "./chartMath";
export { Dialog, ReviewDialog, type DialogProps, type ReviewChange, type ReviewDialogProps } from "./Dialog";
export { ToastProvider, useToast, type ToastInput } from "./Toast";
export {
  ChoiceCard,
  ChoiceGroup,
  EmptyState,
  EntryList,
  EntryRow,
  Meter,
  ProgressSegments,
  Stepper,
  type ChoiceCardProps,
  type EmptyStateProps,
  type EntryRowProps,
  type MeterProps,
  type Step,
  type StepperProps,
} from "./controls";
export { WorldMap, type MapRoute, type MapSite, type WorldMapProps } from "./WorldMap";
export { project } from "./logic";
