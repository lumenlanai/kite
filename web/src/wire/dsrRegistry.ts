import { DSR_TA_ERROR_CODES, type DSRTAWireType } from './dsrTA'
import { DSR_PH_ERROR_CODES, type DSRPHWireType } from './dsrPH'
import { DSR_AT_ERROR_CODES, type DSRATWireType } from './dsrAT'
import { DSR_DF_ERROR_CODES, type DSRDFWireType } from './dsrDF'
import { DSR_RD_ERROR_CODES, type DSRRDWireType } from './dsrRD'
import { DSR_DC_ERROR_CODES, type DSRDCWireType } from './dsrDC'
import { DSR_UI_ERROR_CODES, type DSRUIWireType } from './dsrUI'
import { DSR_RM_ERROR_CODES, type DSRRMWireType } from './dsrRM'
import { DSR_WT_ERROR_CODES, type DSRWTWireType } from './dsrWT'

export type DSRWireType = DSRTAWireType | DSRPHWireType | DSRATWireType | DSRDFWireType | DSRRDWireType | DSRDCWireType | DSRUIWireType | DSRRMWireType | DSRWTWireType
export const DSR_ERROR_CODES = [
  ...DSR_TA_ERROR_CODES,
  ...DSR_PH_ERROR_CODES,
  ...DSR_AT_ERROR_CODES,
  ...DSR_DF_ERROR_CODES,
  ...DSR_RD_ERROR_CODES,
  ...DSR_DC_ERROR_CODES,
  ...DSR_UI_ERROR_CODES,
  ...DSR_RM_ERROR_CODES,
  ...DSR_WT_ERROR_CODES,
] as const
export type DSRErrorCode = typeof DSR_ERROR_CODES[number]
